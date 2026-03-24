package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type skillFilterConfig struct {
	Groups []string `json:"groups"`
	Files  []string `json:"files"`
}

type compiledSkillFilter struct {
	groupPatterns []*regexp.Regexp
	filePatterns  []*regexp.Regexp
	path          string
}

type portEntity struct {
	Identifier string
	Title      string
	Properties map[string]any
	Relations  map[string]string
}

type rawPortEntityList struct {
	Entities []map[string]any `json:"entities"`
}

type filteredSkills struct {
	skillGroups     []portEntity
	skills          []portEntity
	fetchedSkillIDs []string
}

type skillFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func main() {
	repoRoot := resolveRepoRoot()
	env, err := mergedEnv(repoRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[port-skills] %v\n", err)
		os.Exit(0)
	}

	target := detectRuntimeTarget()
	logger, err := newDebugLogger(env)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[port-skills][%s] %v\n", target, err)
		os.Exit(0)
	}

	if err := run(repoRoot, target, env, logger); err != nil {
		logger.log("Port skills hook failed", map[string]any{
			"target": target,
			"error":  err.Error(),
		})
		fmt.Fprintf(os.Stderr, "[port-skills][%s] %v\n", target, err)
		os.Exit(0)
	}
}

func run(repoRoot string, target runtimeTarget, env map[string]string, logger debugLogger) error {
	logger.log("Port skills hook started", map[string]any{
		"repoRoot": repoRoot,
		"target":   target,
	})

	token, portBaseURL, err := resolvePortAccessToken(repoRoot, env, logger)
	if err != nil {
		return err
	}

	skillGroups, err := fetchEntities(portBaseURL, token, "skill_group", logger)
	if err != nil {
		return err
	}

	skills, err := fetchEntities(portBaseURL, token, "skill", logger)
	if err != nil {
		return err
	}

	filtered, err := applySkillFilter(logger, skillGroups, skills)
	if err != nil {
		return err
	}

	logger.log("Port skills hook fetched skill data", map[string]any{
		"target":             target,
		"skillGroupCount":    len(skillGroups),
		"skillCount":         len(skills),
		"filteredSkillCount": len(filtered.skills),
	})

	if len(skills) > 0 {
		skillRoots, err := getSkillRoots()
		if err != nil {
			return err
		}

		if err := writeAgentSkillFiles(skillRoots, filtered.skills, filtered.fetchedSkillIDs, logger); err != nil {
			return err
		}
		logger.log("Port skills hook wrote user skill directories", map[string]any{
			"target":     target,
			"skillRoots": skillRoots,
			"skillCount": len(filtered.skills),
		})
	}

	if target == targetCursor {
		context := formatSkillsContext(filtered.skillGroups, filtered.skills)
		if context != "" {
			if _, err := os.Stdout.WriteString(fmt.Sprintf(`{"additional_context":%s}`, mustJSONString(context))); err != nil {
				return err
			}
		}
	}

	logger.log("Port skills hook completed successfully", map[string]any{"target": target})
	return nil
}

func fetchEntities(portBaseURL, token, blueprint string, logger debugLogger) ([]portEntity, error) {
	logger.log("Fetching Port entities", map[string]any{
		"portBaseURL": portBaseURL,
		"blueprint":   blueprint,
	})

	headers := map[string]string{"Authorization": "Bearer " + token}
	var response rawPortEntityList
	err := doJSONRequest(http.MethodGet, portBaseURL+"/v1/blueprints/"+blueprint+"/entities", headers, nil, &response)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.statusCode == http.StatusNotFound {
			return []portEntity{}, nil
		}
		return nil, err
	}

	entities := make([]portEntity, 0, len(response.Entities))
	for _, raw := range response.Entities {
		entity, ok := normalizePortEntity(raw)
		if !ok {
			continue
		}
		entities = append(entities, entity)
	}

	logger.log("Fetched Port entities successfully", map[string]any{
		"blueprint": blueprint,
		"count":     len(entities),
	})
	return entities, nil
}

func normalizePortEntity(raw map[string]any) (portEntity, bool) {
	identifier := stringValue(raw["identifier"])
	if identifier == "" {
		return portEntity{}, false
	}

	properties := map[string]any{}
	if rawProperties, ok := raw["properties"].(map[string]any); ok {
		properties = rawProperties
	}

	return portEntity{
		Identifier: identifier,
		Title:      stringValue(raw["title"]),
		Properties: properties,
		Relations:  normalizeRelations(raw["relations"]),
	}, true
}

func normalizeRelations(raw any) map[string]string {
	relations := map[string]string{}
	rawMap, ok := raw.(map[string]any)
	if !ok {
		return relations
	}

	for key, value := range rawMap {
		switch typed := value.(type) {
		case string:
			if typed != "" {
				relations[key] = typed
			}
		case []any:
			for _, item := range typed {
				text := stringValue(item)
				if text != "" {
					relations[key] = text
					break
				}
			}
		}
	}

	return relations
}

func applySkillFilter(logger debugLogger, skillGroups, skills []portEntity) (filteredSkills, error) {
	filter, err := loadSkillFilter(logger)
	if err != nil {
		return filteredSkills{}, err
	}

	fetchedIDs := make([]string, 0, len(skills))
	for _, skill := range skills {
		if skill.Identifier != "" {
			fetchedIDs = append(fetchedIDs, skill.Identifier)
		}
	}

	if filter == nil {
		return filteredSkills{
			skillGroups:     skillGroups,
			skills:          skills,
			fetchedSkillIDs: fetchedIDs,
		}, nil
	}

	groupByID := map[string]portEntity{}
	for _, group := range skillGroups {
		groupByID[group.Identifier] = group
	}

	selected := []portEntity{}
	includedGroupIDs := map[string]struct{}{}

	for _, skill := range skills {
		groupID := skill.Relations["skill_group"]
		group, hasGroup := groupByID[groupID]

		fileMatches := len(filter.filePatterns) > 0 && matchesAnyPattern(entityMatchValues(skill), filter.filePatterns)

		groupValues := []string{groupID}
		if hasGroup {
			groupValues = append(groupValues, entityMatchValues(group)...)
		}
		groupMatches := len(filter.groupPatterns) > 0 && matchesAnyPattern(uniqueStrings(groupValues), filter.groupPatterns)

		if fileMatches || groupMatches {
			selected = append(selected, skill)
			if groupID != "" {
				includedGroupIDs[groupID] = struct{}{}
			}
		}
	}

	filteredGroups := []portEntity{}
	for _, group := range skillGroups {
		if _, ok := includedGroupIDs[group.Identifier]; ok {
			filteredGroups = append(filteredGroups, group)
		}
	}

	logger.log("Applied Port skills filter", map[string]any{
		"originalSkillCount": len(skills),
		"filteredSkillCount": len(selected),
		"filterPath":         filter.path,
	})

	return filteredSkills{
		skillGroups:     filteredGroups,
		skills:          selected,
		fetchedSkillIDs: fetchedIDs,
	}, nil
}

func loadSkillFilter(logger debugLogger) (*compiledSkillFilter, error) {
	paths, err := getPortPaths()
	if err != nil {
		return nil, err
	}

	if !pathExists(paths.skillsFilterPath) {
		return nil, nil
	}

	var config skillFilterConfig
	if err := readJSONFile(paths.skillsFilterPath, &config); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", paths.skillsFilterPath, err)
	}

	groupPatterns, err := compileRegexList(config.Groups, "groups")
	if err != nil {
		return nil, err
	}

	filePatterns, err := compileRegexList(config.Files, "files")
	if err != nil {
		return nil, err
	}

	logger.log("Loaded Port skills filter", map[string]any{
		"skillsFilterPath":  paths.skillsFilterPath,
		"groupPatternCount": len(groupPatterns),
		"filePatternCount":  len(filePatterns),
	})

	if len(groupPatterns) == 0 && len(filePatterns) == 0 {
		return nil, nil
	}

	return &compiledSkillFilter{
		groupPatterns: groupPatterns,
		filePatterns:  filePatterns,
		path:          paths.skillsFilterPath,
	}, nil
}

func compileRegexList(patterns []string, label string) ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for index, pattern := range patterns {
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid regex in %s[%d]: %s: %w", label, index, pattern, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

func matchesAnyPattern(values []string, patterns []*regexp.Regexp) bool {
	for _, pattern := range patterns {
		for _, value := range values {
			if pattern.MatchString(value) {
				return true
			}
		}
	}
	return false
}

func entityMatchValues(entity portEntity) []string {
	return uniqueStrings([]string{entity.Identifier, entity.Title})
}

func writeAgentSkillFiles(skillRoots []string, skills []portEntity, fetchedSkillIDs []string, logger debugLogger) error {
	selectedIDs := map[string]struct{}{}
	for _, skill := range skills {
		selectedIDs[skill.Identifier] = struct{}{}
	}

	for _, skillRoot := range skillRoots {
		if err := ensureDir(skillRoot); err != nil {
			return err
		}

		for _, skillID := range fetchedSkillIDs {
			if _, ok := selectedIDs[skillID]; ok {
				continue
			}

			skillDir := filepath.Join(skillRoot, skillID)
			if pathExists(skillDir) {
				if err := os.RemoveAll(skillDir); err != nil {
					return err
				}
			}
		}

		for _, skill := range skills {
			skillDir := filepath.Join(skillRoot, skill.Identifier)
			if err := os.RemoveAll(skillDir); err != nil {
				return err
			}
			if err := ensureDir(skillDir); err != nil {
				return err
			}

			description := propertyString(skill.Properties, "description")
			body := propertyString(skill.Properties, "instructions")
			if body == "" {
				body = fmt.Sprintf("# %s\n\n_No instructions provided._\n", firstNonEmpty(skill.Title, skill.Identifier))
			}

			content := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s", skill.Identifier, description, body)
			if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
				return err
			}

			for _, ref := range propertySkillFiles(skill.Properties, "references") {
				refPath := filepath.Join(skillDir, ref.Path)
				if err := ensureDir(filepath.Dir(refPath)); err != nil {
					return err
				}
				if err := os.WriteFile(refPath, []byte(ref.Content), 0o644); err != nil {
					return err
				}
			}

			for _, asset := range propertySkillFiles(skill.Properties, "assets") {
				assetPath := filepath.Join(skillDir, asset.Path)
				if err := ensureDir(filepath.Dir(assetPath)); err != nil {
					return err
				}
				if err := os.WriteFile(assetPath, []byte(asset.Content), 0o644); err != nil {
					return err
				}
			}
		}
	}

	logger.log("Wrote agent skill files", map[string]any{
		"skillRoots": skillRoots,
		"skillCount": len(skills),
	})
	return nil
}

func propertyString(properties map[string]any, key string) string {
	if properties == nil {
		return ""
	}
	if value, ok := properties[key]; ok {
		return stringValue(value)
	}
	return ""
}

func propertySkillFiles(properties map[string]any, key string) []skillFile {
	raw, ok := properties[key]
	if !ok {
		return nil
	}

	items, ok := raw.([]any)
	if !ok {
		return nil
	}

	files := []skillFile{}
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		pathValue := stringValue(entry["path"])
		contentValue := stringValue(entry["content"])
		if pathValue == "" || contentValue == "" {
			continue
		}
		files = append(files, skillFile{Path: pathValue, Content: contentValue})
	}

	return files
}

func formatSkillsContext(skillGroups, skills []portEntity) string {
	if len(skills) == 0 {
		return ""
	}

	groupTitles := map[string]string{}
	for _, group := range skillGroups {
		groupTitles[group.Identifier] = firstNonEmpty(group.Title, group.Identifier)
	}

	grouped := map[string][]string{}
	ungrouped := []string{}

	for _, skill := range skills {
		groupID := skill.Relations["skill_group"]
		name := firstNonEmpty(skill.Title, skill.Identifier)
		description := propertyString(skill.Properties, "description")
		entry := fmt.Sprintf("  - **%s**: %s", name, description)
		if groupID != "" {
			grouped[groupID] = append(grouped[groupID], entry)
		} else {
			ungrouped = append(ungrouped, entry)
		}
	}

	lines := []string{"## Available Agent Skills (from Port)", ""}
	for _, group := range skillGroups {
		entries := grouped[group.Identifier]
		if len(entries) == 0 {
			continue
		}
		lines = append(lines, "### "+firstNonEmpty(groupTitles[group.Identifier], group.Identifier))
		lines = append(lines, entries...)
		lines = append(lines, "")
	}

	if len(ungrouped) > 0 {
		lines = append(lines, "### Other")
		lines = append(lines, ungrouped...)
		lines = append(lines, "")
	}

	lines = append(lines, "> When the user asks about something that matches a skill above, proactively suggest using it.")
	return strings.Join(lines, "\n")
}

func mustJSONString(value string) string {
	data, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(data)
}
