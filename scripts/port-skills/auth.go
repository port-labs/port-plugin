package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	defaultPortBaseURL  = "https://api.getport.io"
	defaultAuthBaseURL  = "https://auth.getport.io"
	oauthTimeout        = 3 * time.Minute
	oauthScopes         = "openid profile email offline_access"
	publicOAuthClientID = "bY90kSHEuHEmQy6vtABmoQITeH4N6SFA"
)

type runtimeTarget string

const (
	targetClaude  runtimeTarget = "claude"
	targetCursor  runtimeTarget = "cursor"
	targetUnknown runtimeTarget = "unknown"
)

type portPaths struct {
	portDir          string
	configPath       string
	tokenCachePath   string
	oauthSessionPath string
	skillsFilterPath string
}

type debugLogger struct {
	enabled bool
	logPath string
}

type authCredentials struct {
	direct       bool
	accessToken  string
	clientID     string
	clientSecret string
}

type tokenCache struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   int64  `json:"expiresAt"`
	PortBaseURL string `json:"portBaseURL"`
}

type oauthSession struct {
	AccessToken           string `json:"accessToken"`
	RefreshToken          string `json:"refreshToken"`
	ExpiresAt             int64  `json:"expiresAt"`
	PortBaseURL           string `json:"portBaseUrl"`
	AuthBaseURL           string `json:"authBaseUrl"`
	RequestedOrganization string `json:"requestedOrganization"`
	Email                 string `json:"email"`
	OrgID                 string `json:"orgId"`
	OrgName               string `json:"orgName"`
	CreatedAt             string `json:"createdAt"`
	UpdatedAt             string `json:"updatedAt"`
}

type tokenResponse struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int64
}

type jwtClaims struct {
	Email   string
	OrgID   string
	OrgName string
}

type oauthCallbackResult struct {
	code string
	err  error
}

type httpStatusError struct {
	statusCode int
	message    string
}

func (e *httpStatusError) Error() string {
	return e.message
}

var httpClient = &http.Client{Timeout: 30 * time.Second}
var secretFieldRegexp = regexp.MustCompile(`(?i)token|secret|authorization|code_verifier|access_token|refresh_token`)

func resolveRepoRoot() string {
	cwd, err := os.Getwd()
	if err == nil && cwd != "" {
		return cwd
	}

	exePath, _ := os.Executable()
	return filepath.Clean(filepath.Join(filepath.Dir(exePath), "..", ".."))
}

func detectRuntimeTarget() runtimeTarget {
	exePath, err := os.Executable()
	if err != nil {
		return targetUnknown
	}

	normalized := filepath.ToSlash(exePath)
	switch {
	case strings.Contains(normalized, "/.cursor/"):
		return targetCursor
	case strings.Contains(normalized, "/.claude/"):
		return targetClaude
	default:
		return targetUnknown
	}
}

func resolveUserHomeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		return home, nil
	}

	for _, key := range []string{"HOME", "USERPROFILE"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value, nil
		}
	}

	return "", errors.New("failed to resolve user home directory")
}

func getPortPaths() (portPaths, error) {
	home, err := resolveUserHomeDir()
	if err != nil {
		return portPaths{}, err
	}

	portDir := filepath.Join(home, ".port")
	return portPaths{
		portDir:          portDir,
		configPath:       filepath.Join(portDir, "config"),
		tokenCachePath:   filepath.Join(portDir, "token-cache.json"),
		oauthSessionPath: filepath.Join(portDir, "oauth-session.json"),
		skillsFilterPath: filepath.Join(portDir, "skills-filter.json"),
	}, nil
}

func getSkillRoots() ([]string, error) {
	home, err := resolveUserHomeDir()
	if err != nil {
		return nil, err
	}

	return []string{
		filepath.Join(home, ".cursor", "skills"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".agents", "skills"),
	}, nil
}

func mergedEnv(repoRoot string) (map[string]string, error) {
	env := map[string]string{}
	paths, err := getPortPaths()
	if err != nil {
		return nil, err
	}

	mergeStringMap(env, readDotEnvFile(paths.configPath))
	mergeStringMap(env, readDotEnvFile(filepath.Join(repoRoot, ".env")))
	mergeStringMap(env, readDotEnvFile(filepath.Join(repoRoot, ".env.local")))

	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}

	return env, nil
}

func newDebugLogger(env map[string]string) (debugLogger, error) {
	paths, err := getPortPaths()
	if err != nil {
		return debugLogger{}, err
	}

	configured := env["PORT_SKILLS_DEBUG_LOG"]
	if configured == "" {
		configured = filepath.Join(paths.portDir, fmt.Sprintf("port-skills-debug-%s.log", time.Now().UTC().Format("20060102T150405Z")))
	}

	if !filepath.IsAbs(configured) {
		configured = filepath.Join(paths.portDir, configured)
	}

	return debugLogger{
		enabled: truthy(env["PORT_SKILLS_DEBUG"]),
		logPath: configured,
	}, nil
}

func (l debugLogger) log(message string, details any) {
	if !l.enabled {
		return
	}

	entry := map[string]any{
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"pid":       os.Getpid(),
		"message":   message,
	}
	if details != nil {
		entry["details"] = sanitizeForLog(details)
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return
	}

	if err := ensureDir(filepath.Dir(l.logPath)); err != nil {
		return
	}

	f, err := os.OpenFile(l.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(data, '\n'))
}

func sanitizeForLog(value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		if len(typed) > 800 {
			return typed[:800] + "...[truncated]"
		}
		return typed
	case []string:
		items := make([]any, 0, len(typed))
		for _, item := range typed {
			items = append(items, sanitizeForLog(item))
		}
		return items
	case []any:
		items := make([]any, 0, len(typed))
		for _, item := range typed {
			items = append(items, sanitizeForLog(item))
		}
		return items
	case map[string]any:
		sanitized := map[string]any{}
		for key, item := range typed {
			if secretFieldRegexp.MatchString(key) {
				sanitized[key] = "[redacted]"
			} else {
				sanitized[key] = sanitizeForLog(item)
			}
		}
		return sanitized
	default:
		return typed
	}
}

func resolvePortAccessToken(repoRoot string, env map[string]string, logger debugLogger) (string, string, error) {
	portBaseURL := getPortBaseURL(env)
	authBaseURL := getAuthBaseURL(env, portBaseURL)
	requestedOrg := strings.TrimSpace(env["PORT_ORGANIZATION"])
	if requestedOrg == "" {
		requestedOrg = strings.TrimSpace(env["PORT_ORG_ID"])
	}

	credentials := loadCredentials(env)
	session, err := readOAuthSession(portBaseURL, authBaseURL, requestedOrg)
	if err != nil {
		return "", "", err
	}

	logger.log("Resolving Port access token", map[string]any{
		"portBaseURL":            portBaseURL,
		"authBaseURL":            authBaseURL,
		"hasEnvAccessToken":      env["PORT_ACCESS_TOKEN"] != "",
		"hasEnvClientCredential": env["PORT_CLIENT_ID"] != "" && env["PORT_CLIENT_SECRET"] != "",
		"hasOAuthSession":        session != nil,
		"requestedOrganization":  requestedOrg,
		"debugLogPath":           logger.logPath,
	})

	if credentials != nil && credentials.direct {
		logger.log("Using direct access token from environment", nil)
		return credentials.accessToken, portBaseURL, nil
	}

	cached, err := readTokenCache(portBaseURL)
	if err != nil {
		return "", "", err
	}
	if cached != "" {
		logger.log("Using cached access token", nil)
		return cached, portBaseURL, nil
	}

	if credentials != nil {
		token, err := exchangeClientCredentials(portBaseURL, credentials.clientID, credentials.clientSecret, logger)
		if err != nil {
			return "", "", err
		}
		logger.log("Resolved Port access token successfully via client credentials", nil)
		return token, portBaseURL, nil
	}

	if session != nil {
		refreshed, err := refreshOAuthAccessToken(*session, logger)
		if err == nil {
			session.AccessToken = refreshed.AccessToken
			if refreshed.RefreshToken != "" {
				session.RefreshToken = refreshed.RefreshToken
			}
			session.ExpiresAt = accessTokenExpiresAt(refreshed)
			session.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			if err := writeOAuthSession(*session); err != nil {
				return "", "", err
			}
			if err := writeTokenCache(refreshed.AccessToken, refreshed.ExpiresIn, portBaseURL); err != nil {
				return "", "", err
			}
			logger.log("Resolved Port access token successfully via OAuth refresh", nil)
			return refreshed.AccessToken, portBaseURL, nil
		}

		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && (statusErr.statusCode == 400 || statusErr.statusCode == 401 || statusErr.statusCode == 403) {
			_ = clearOAuthSession()
			logger.log("Stored OAuth session was rejected; falling back to browser sign-in", map[string]any{
				"statusCode": statusErr.statusCode,
			})
		} else if err != nil {
			return "", "", err
		}
	}

	token, err := bootstrapWithBrowser(portBaseURL, authBaseURL, requestedOrg, logger)
	if err != nil {
		return "", "", err
	}

	logger.log("Resolved Port access token successfully via browser sign-in", nil)
	return token, portBaseURL, nil
}

func loadCredentials(env map[string]string) *authCredentials {
	if token := strings.TrimSpace(env["PORT_ACCESS_TOKEN"]); token != "" {
		return &authCredentials{direct: true, accessToken: token}
	}

	clientID := strings.TrimSpace(env["PORT_CLIENT_ID"])
	clientSecret := strings.TrimSpace(env["PORT_CLIENT_SECRET"])
	if clientID != "" && clientSecret != "" {
		return &authCredentials{clientID: clientID, clientSecret: clientSecret}
	}

	return nil
}

func readTokenCache(portBaseURL string) (string, error) {
	paths, err := getPortPaths()
	if err != nil {
		return "", err
	}

	var cache tokenCache
	if err := readJSONFile(paths.tokenCachePath, &cache); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", nil
	}

	if cache.PortBaseURL != "" && normalizeBaseURL(cache.PortBaseURL) != normalizeBaseURL(portBaseURL) {
		return "", nil
	}

	if cache.AccessToken != "" && cache.ExpiresAt > time.Now().Add(time.Minute).UnixMilli() {
		return cache.AccessToken, nil
	}

	return "", nil
}

func writeTokenCache(accessToken string, expiresIn int64, portBaseURL string) error {
	paths, err := getPortPaths()
	if err != nil {
		return err
	}

	if expiresIn <= 0 {
		expiresIn = 3600
	}

	cache := tokenCache{
		AccessToken: accessToken,
		ExpiresAt:   time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli(),
		PortBaseURL: normalizeBaseURL(portBaseURL),
	}

	return writeJSONFile(paths.tokenCachePath, cache)
}

func readOAuthSession(portBaseURL, authBaseURL, requestedOrg string) (*oauthSession, error) {
	paths, err := getPortPaths()
	if err != nil {
		return nil, err
	}

	var session oauthSession
	if err := readJSONFile(paths.oauthSessionPath, &session); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, nil
	}

	if normalizeBaseURL(session.PortBaseURL) != normalizeBaseURL(portBaseURL) {
		return nil, nil
	}
	if normalizeBaseURL(session.AuthBaseURL) != normalizeBaseURL(authBaseURL) {
		return nil, nil
	}
	if strings.TrimSpace(session.RequestedOrganization) != strings.TrimSpace(requestedOrg) {
		return nil, nil
	}
	if strings.TrimSpace(session.RefreshToken) == "" {
		return nil, nil
	}

	return &session, nil
}

func writeOAuthSession(session oauthSession) error {
	paths, err := getPortPaths()
	if err != nil {
		return err
	}
	return writeJSONFile(paths.oauthSessionPath, session)
}

func clearOAuthSession() error {
	paths, err := getPortPaths()
	if err != nil {
		return err
	}
	if !pathExists(paths.oauthSessionPath) {
		return nil
	}
	return os.Remove(paths.oauthSessionPath)
}

func exchangeClientCredentials(portBaseURL, clientID, clientSecret string, logger debugLogger) (string, error) {
	logger.log("Exchanging client credentials for access token", map[string]any{
		"portBaseURL": portBaseURL,
		"clientID":    clientID,
	})

	body := map[string]string{
		"clientId":     clientID,
		"clientSecret": clientSecret,
	}

	var raw map[string]any
	if err := doJSONRequest(http.MethodPost, portBaseURL+"/v1/auth/access_token", nil, body, &raw); err != nil {
		return "", err
	}

	token, err := parseTokenResponse(raw)
	if err != nil {
		return "", err
	}

	if err := writeTokenCache(token.AccessToken, token.ExpiresIn, portBaseURL); err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

func refreshOAuthAccessToken(session oauthSession, logger debugLogger) (tokenResponse, error) {
	logger.log("Refreshing OAuth access token", map[string]any{
		"authBaseURL": session.AuthBaseURL,
	})

	values := url.Values{}
	values.Set("grant_type", "refresh_token")
	values.Set("client_id", publicOAuthClientID)
	values.Set("refresh_token", session.RefreshToken)

	var raw map[string]any
	if err := doFormRequest(http.MethodPost, session.AuthBaseURL+"/oauth/token", nil, values, &raw); err != nil {
		return tokenResponse{}, err
	}

	return parseTokenResponse(raw)
}

func bootstrapWithBrowser(portBaseURL, authBaseURL, requestedOrg string, logger debugLogger) (string, error) {
	state, err := randomBase64URL(24)
	if err != nil {
		return "", err
	}

	verifier, challenge, err := createPKCEPair()
	if err != nil {
		return "", err
	}

	server, redirectURL, resultCh, err := startOAuthCallbackServer(state, logger)
	if err != nil {
		return "", err
	}
	defer server.Close()

	authURL, err := buildAuthorizationURL(authBaseURL, portBaseURL, redirectURL, state, challenge, requestedOrg)
	if err != nil {
		return "", err
	}

	fmt.Fprintln(os.Stderr, "Opening Port sign-in in your browser...")
	logger.log("Prepared authorization URL", map[string]any{
		"redirectURL":           redirectURL,
		"requestedOrganization": requestedOrg,
	})
	openBrowser(authURL.String(), logger)

	select {
	case result := <-resultCh:
		if result.err != nil {
			return "", result.err
		}

		token, err := exchangeAuthorizationCode(authBaseURL, result.code, redirectURL, verifier, logger)
		if err != nil {
			return "", err
		}

		claims := decodeJWTClaims(token.AccessToken, portBaseURL)
		if claims.OrgID == "" {
			return "", errors.New("Port sign-in succeeded, but the returned access token is missing an orgId claim")
		}

		now := time.Now().UTC().Format(time.RFC3339)
		session := oauthSession{
			AccessToken:           token.AccessToken,
			RefreshToken:          token.RefreshToken,
			ExpiresAt:             accessTokenExpiresAt(token),
			PortBaseURL:           portBaseURL,
			AuthBaseURL:           authBaseURL,
			RequestedOrganization: requestedOrg,
			Email:                 claims.Email,
			OrgID:                 claims.OrgID,
			OrgName:               claims.OrgName,
			CreatedAt:             now,
			UpdatedAt:             now,
		}

		if err := writeOAuthSession(session); err != nil {
			return "", err
		}
		if err := writeTokenCache(token.AccessToken, token.ExpiresIn, portBaseURL); err != nil {
			return "", err
		}

		paths, err := getPortPaths()
		if err == nil {
			fmt.Fprintf(os.Stderr, "Saved Port OAuth session to %s\n", paths.oauthSessionPath)
		}

		return token.AccessToken, nil
	case <-time.After(oauthTimeout):
		return "", errors.New("timed out waiting for Port sign-in to finish")
	}
}

func buildAuthorizationURL(authBaseURL, portBaseURL, redirectURL, state, challenge, requestedOrg string) (*url.URL, error) {
	authURL, err := url.Parse(authBaseURL + "/authorize")
	if err != nil {
		return nil, err
	}

	params := url.Values{}
	params.Set("audience", portBaseURL)
	params.Set("response_type", "code")
	params.Set("client_id", publicOAuthClientID)
	params.Set("redirect_uri", redirectURL)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")
	params.Set("scope", oauthScopes)
	params.Set("state", state)
	if requestedOrg != "" {
		params.Set("organization", requestedOrg)
	}
	authURL.RawQuery = params.Encode()
	return authURL, nil
}

func startOAuthCallbackServer(expectedState string, logger debugLogger) (*http.Server, string, chan oauthCallbackResult, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:4321")
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to start OAuth callback server on 127.0.0.1:4321: %w", err)
	}

	resultCh := make(chan oauthCallbackResult, 1)
	mux := http.NewServeMux()
	server := &http.Server{Handler: mux}
	redirectURL := "http://127.0.0.1:4321/oauth/callback"

	mux.HandleFunc("/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		logger.log("Received OAuth callback request", map[string]any{
			"pathname": r.URL.Path,
		})

		if errCode := r.URL.Query().Get("error"); errCode != "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<html><body><h1>Port sign-in failed.</h1><p>You can close this window and try again.</p></body></html>"))
			resultCh <- oauthCallbackResult{err: fmt.Errorf("Port sign-in failed: %s", firstNonEmpty(r.URL.Query().Get("error_description"), errCode))}
			return
		}

		state := r.URL.Query().Get("state")
		code := r.URL.Query().Get("code")
		if code == "" || state != expectedState {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<html><body><h1>Invalid OAuth callback.</h1><p>You can close this window and try again.</p></body></html>"))
			resultCh <- oauthCallbackResult{err: errors.New("Port sign-in failed: invalid OAuth callback")}
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body><h1>Port sign-in complete.</h1><p>You can close this window and return to your editor.</p></body></html>"))
		resultCh <- oauthCallbackResult{code: code}
	})

	go func() {
		_ = server.Serve(listener)
	}()

	logger.log("Started OAuth callback server", map[string]any{"redirectURL": redirectURL})
	return server, redirectURL, resultCh, nil
}

func exchangeAuthorizationCode(authBaseURL, code, redirectURL, verifier string, logger debugLogger) (tokenResponse, error) {
	logger.log("Exchanging OAuth authorization code", map[string]any{
		"redirectURL": redirectURL,
	})

	values := url.Values{}
	values.Set("grant_type", "authorization_code")
	values.Set("client_id", publicOAuthClientID)
	values.Set("code", code)
	values.Set("redirect_uri", redirectURL)
	values.Set("code_verifier", verifier)

	var raw map[string]any
	if err := doFormRequest(http.MethodPost, authBaseURL+"/oauth/token", nil, values, &raw); err != nil {
		return tokenResponse{}, err
	}

	return parseTokenResponse(raw)
}

func openBrowser(targetURL string, logger debugLogger) {
	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}

	if err := cmd.Start(); err != nil {
		logger.log("Browser open failed; manual URL required", map[string]any{"url": targetURL})
		fmt.Fprintf(os.Stderr, "Could not open the browser automatically. Open this URL manually: %s\n", targetURL)
		return
	}

	logger.log("Opened browser for Port sign-in", map[string]any{"url": targetURL})
}

func doJSONRequest(method, requestURL string, headers map[string]string, body any, into any) error {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, requestURL, bodyReader)
	if err != nil {
		return err
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newStatusError(resp)
	}

	if into == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	return json.NewDecoder(resp.Body).Decode(into)
}

func doFormRequest(method, requestURL string, headers map[string]string, values url.Values, into any) error {
	req, err := http.NewRequest(method, requestURL, strings.NewReader(values.Encode()))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newStatusError(resp)
	}

	if into == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	return json.NewDecoder(resp.Body).Decode(into)
}

func newStatusError(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = resp.Status
	}
	return &httpStatusError{
		statusCode: resp.StatusCode,
		message:    fmt.Sprintf("%d %s", resp.StatusCode, message),
	}
}

func parseTokenResponse(raw map[string]any) (tokenResponse, error) {
	token := tokenResponse{
		AccessToken:  firstNonEmpty(stringValue(raw["access_token"]), stringValue(raw["accessToken"])),
		RefreshToken: stringValue(raw["refresh_token"]),
		ExpiresIn:    firstPositiveInt64(int64Value(raw["expires_in"]), int64Value(raw["expiresIn"])),
	}
	if token.AccessToken == "" {
		return tokenResponse{}, errors.New("token response is missing an access token")
	}
	return token, nil
}

func decodeJWTClaims(token, portBaseURL string) jwtClaims {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return jwtClaims{}
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtClaims{}
	}

	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return jwtClaims{}
	}

	normalized := normalizeBaseURL(portBaseURL)
	alternate := strings.Replace(normalized, ".getport.io", ".port.io", 1)

	return jwtClaims{
		Email: firstNonEmpty(
			stringValue(raw["email"]),
			stringValue(raw[normalized+"/email"]),
			stringValue(raw[alternate+"/email"]),
		),
		OrgID: firstNonEmpty(
			stringValue(raw["orgId"]),
			stringValue(raw[normalized+"/orgId"]),
			stringValue(raw[alternate+"/orgId"]),
		),
		OrgName: firstNonEmpty(
			stringValue(raw["orgName"]),
			stringValue(raw[normalized+"/orgName"]),
			stringValue(raw[alternate+"/orgName"]),
		),
	}
}

func accessTokenExpiresAt(token tokenResponse) int64 {
	if token.ExpiresIn > 0 {
		return time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UnixMilli()
	}
	return time.Now().Add(time.Hour).UnixMilli()
}

func createPKCEPair() (string, string, error) {
	verifier, err := randomBase64URL(48)
	if err != nil {
		return "", "", err
	}

	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomBase64URL(byteCount int) (string, error) {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func getPortBaseURL(env map[string]string) string {
	return normalizeBaseURL(firstNonEmpty(env["PORT_BASE_URL"], env["PORT_API_BASE_URL"], defaultPortBaseURL))
}

func getAuthBaseURL(env map[string]string, portBaseURL string) string {
	return normalizeBaseURL(firstNonEmpty(env["PORT_AUTH_BASE_URL"], deriveAuthBaseURL(portBaseURL), defaultAuthBaseURL))
}

func deriveAuthBaseURL(portBaseURL string) string {
	parsed, err := url.Parse(normalizeBaseURL(portBaseURL))
	if err != nil {
		return defaultAuthBaseURL
	}

	host := parsed.Hostname()
	switch {
	case strings.HasPrefix(host, "api."):
		parsed.Host = strings.Replace(parsed.Host, "api.", "auth.", 1)
	case strings.HasPrefix(host, "api-"):
		parsed.Host = strings.Replace(parsed.Host, "api-", "auth-", 1)
	default:
		return defaultAuthBaseURL
	}

	parsed.Path = ""
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return normalizeBaseURL(parsed.String())
}

func readDotEnvFile(filePath string) map[string]string {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return map[string]string{}
	}
	return parseDotEnv(string(content))
}

func parseDotEnv(content string) map[string]string {
	parsed := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		withoutExport := strings.TrimSpace(strings.TrimPrefix(trimmed, "export "))
		key, rawValue, ok := strings.Cut(withoutExport, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		parsed[strings.TrimSpace(key)] = parseEnvValue(rawValue)
	}
	return parsed
}

func parseEnvValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 {
		if (trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'') {
			return strings.ReplaceAll(trimmed[1:len(trimmed)-1], `\n`, "\n")
		}
	}
	return trimmed
}

func mergeStringMap(dst, src map[string]string) {
	for key, value := range src {
		dst[key] = value
	}
}

func readJSONFile(filePath string, into any) error {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	return json.Unmarshal(content, into)
}

func writeJSONFile(filePath string, value any) error {
	if err := ensureDir(filepath.Dir(filePath)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filePath, data, 0o644)
}

func ensureDir(dirPath string) error {
	return os.MkdirAll(dirPath, 0o755)
}

func normalizeBaseURL(raw string) string {
	normalized := strings.TrimRight(strings.TrimSpace(raw), "/")
	return strings.TrimSuffix(normalized, "/v1")
}

func pathExists(target string) bool {
	_, err := os.Stat(target)
	return err == nil
}

func truthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on", "debug":
		return true
	default:
		return false
	}
}

func stringValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func int64Value(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return parsed
	default:
		return 0
	}
}

func firstPositiveInt64(values ...int64) int64 {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func uniqueStrings(values []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
