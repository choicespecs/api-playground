package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const authFile = "auth_profiles.json"

// AuthProfile stores the configuration for a Token API auth flow:
// call a login endpoint, extract a token from the JSON response,
// cache it, and inject it into every subsequent request automatically.
//
// Simple static auth (bearer tokens, API keys, etc.) should be handled
// via {{VARIABLE}} placeholders in request headers instead of auth profiles.
//
// The profile goes through three stages at request time:
//  1. Login request — call LoginURL with LoginBody and LoginHeadersRaw
//  2. Token extraction — traverse the JSON response at TokenPath (dot notation)
//  3. Token injection — set TokenHeaderName: TokenPrefix + token on the outbound request
//
// Tokens are cached in AccessToken + ExpiresAt and written back to authFile
// after each successful fetch so they survive app restarts.
type AuthProfile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // always "login"

	// Step 1 — login request
	LoginMethod     string `json:"login_method,omitempty"`      // GET | POST (default POST)
	LoginURL        string `json:"login_url,omitempty"`         // e.g. https://api.example.com/auth/login
	LoginBodyType   string `json:"login_body_type,omitempty"`   // json | form
	LoginBody       string `json:"login_body,omitempty"`        // credentials body
	LoginHeadersRaw string `json:"login_headers_raw,omitempty"` // "Key: Value" per line

	// Step 2 — extract token from JSON response (dot-notation path)
	TokenPath  string `json:"token_path,omitempty"`  // e.g. "access_token" or "data.token"
	ExpiryPath string `json:"expiry_path,omitempty"` // integer seconds field, e.g. "expires_in"

	// Step 3 — inject token into downstream requests
	TokenHeaderName string `json:"token_header_name,omitempty"` // default: Authorization
	TokenPrefix     string `json:"token_prefix,omitempty"`      // default: "Bearer "

	// Cached token (written back to disk after each fetch)
	AccessToken string `json:"access_token,omitempty"`
	ExpiresAt   int64  `json:"expires_at,omitempty"` // Unix timestamp

	CreatedAt string `json:"created_at"`
}

// ── Persistence ────────────────────────────────────────────────────────────

// loadAuthProfiles reads all auth profiles from authFile.
// Returns an empty slice on any error (file not found, parse failure).
func loadAuthProfiles() []AuthProfile {
	data, err := os.ReadFile(authFile)
	if err != nil {
		return []AuthProfile{}
	}
	var ps []AuthProfile
	if err := json.Unmarshal(data, &ps); err != nil {
		return []AuthProfile{}
	}
	return ps
}

// saveAuthProfiles writes ps to authFile with 2-space indented JSON.
// A nil slice is written as an empty JSON array.
func saveAuthProfiles(ps []AuthProfile) error {
	if ps == nil {
		ps = []AuthProfile{}
	}
	data, _ := json.MarshalIndent(ps, "", "  ")
	return os.WriteFile(authFile, data, 0644)
}

// addAuthProfile prepends a new profile (newest first) and assigns it a
// nanosecond-timestamp ID. Returns the saved profile.
func addAuthProfile(p AuthProfile) AuthProfile {
	ps := loadAuthProfiles()
	p.ID = fmt.Sprintf("%d", time.Now().UnixNano())
	p.CreatedAt = time.Now().Format("Jan 2, 3:04 PM")
	ps = append([]AuthProfile{p}, ps...)
	saveAuthProfiles(ps)
	return p
}

// deleteAuthProfile removes the profile with the given ID from authFile.
// It is a no-op if the ID is not found.
func deleteAuthProfile(id string) {
	ps := loadAuthProfiles()
	out := ps[:0]
	for _, p := range ps {
		if p.ID != id {
			out = append(out, p)
		}
	}
	saveAuthProfiles(out)
}

// getAuthProfile returns the profile with the given ID and true, or the zero
// value and false if not found.
func getAuthProfile(id string) (AuthProfile, bool) {
	for _, p := range loadAuthProfiles() {
		if p.ID == id {
			return p, true
		}
	}
	return AuthProfile{}, false
}

// updateAuthProfile replaces the stored profile that has the same ID as updated.
// Used to write back refreshed token values after a successful login call.
func updateAuthProfile(updated AuthProfile) {
	ps := loadAuthProfiles()
	for i, p := range ps {
		if p.ID == updated.ID {
			ps[i] = updated
			break
		}
	}
	saveAuthProfiles(ps)
}

// ── Auth injection ─────────────────────────────────────────────────────────

// injectAuth retrieves the token for profileID (using the cache unless force
// is true) and sets the appropriate header on req. It is a no-op when
// profileID is empty or the profile has been deleted.
//
// Pass force=true to bypass the cache and fetch a fresh token unconditionally.
// This is used by the 401 auto-retry path in SendRequest.
func injectAuth(req *http.Request, profileID string, force bool) error {
	if profileID == "" {
		return nil
	}
	p, ok := getAuthProfile(profileID)
	if !ok {
		return nil // profile deleted — silently skip
	}

	token, err := getLoginToken(&p, force)
	if err != nil {
		return fmt.Errorf("Token API error: %w", err)
	}

	headerName := p.TokenHeaderName
	if headerName == "" {
		headerName = "Authorization"
	}
	prefix := p.TokenPrefix
	if prefix == "" && strings.EqualFold(headerName, "authorization") {
		prefix = "Bearer "
	}
	req.Header.Set(headerName, prefix+token)
	return nil
}

// ── Token API (login) flow ─────────────────────────────────────────────────

// getLoginToken returns a valid access token for the auth profile p.
// If the cached token is still valid (ExpiresAt > now+30s) and force is false,
// it is returned immediately without a network call. Otherwise the login
// endpoint is called, the response JSON is traversed at TokenPath, the
// expiry is calculated from ExpiryPath (or defaulted to +1 hour), and the
// updated profile is written back to disk.
func getLoginToken(p *AuthProfile, force bool) (string, error) {
	// Return cached token if still valid (30-second buffer)
	if !force && p.AccessToken != "" && p.ExpiresAt > time.Now().Unix()+30 {
		return p.AccessToken, nil
	}

	loginURL := expandVariables(p.LoginURL)
	loginBody := expandVariables(p.LoginBody)

	if loginURL == "" {
		return "", fmt.Errorf("no login URL configured for this profile")
	}

	method := strings.ToUpper(p.LoginMethod)
	if method == "" {
		method = "POST"
	}

	var bodyReader io.Reader
	if loginBody != "" {
		bodyReader = strings.NewReader(loginBody)
	}

	destination, err := url.Parse(loginURL)
	if err != nil || validateDestination(destination) != nil {
		return "", fmt.Errorf("invalid HTTP or HTTPS login destination")
	}
	req, err := http.NewRequest(method, loginURL, bodyReader)
	if err != nil {
		return "", fmt.Errorf("invalid login URL: %w", err)
	}

	switch p.LoginBodyType {
	case "json":
		req.Header.Set("Content-Type", "application/json")
	case "form":
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	for k, v := range parseLoginHeaders(p.LoginHeadersRaw) {
		req.Header.Set(k, v)
	}

	client := outboundClient(15 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("login request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		preview := string(body)
		if len(preview) > 300 {
			preview = preview[:300] + "…"
		}
		return "", fmt.Errorf("login API returned %d: %s", resp.StatusCode, preview)
	}

	var parsed interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("login response is not valid JSON (got: %s…)", string(body[:min(len(body), 80)]))
	}

	tokenPath := p.TokenPath
	if tokenPath == "" {
		tokenPath = "access_token"
	}
	token := extractJSONPath(parsed, tokenPath)
	if token == "" {
		return "", fmt.Errorf("could not find token at path %q in login response.\n\nResponse: %s", tokenPath, string(body[:min(len(body), 400)]))
	}

	p.AccessToken = token

	// Parse optional expiry field; default to +1 hour if absent or unparseable
	if p.ExpiryPath != "" {
		if val := extractJSONPath(parsed, p.ExpiryPath); val != "" {
			if secs, err := strconv.ParseInt(val, 10, 64); err == nil && secs > 0 {
				p.ExpiresAt = time.Now().Unix() + secs
			}
		}
	}
	if p.ExpiresAt <= time.Now().Unix() {
		p.ExpiresAt = time.Now().Unix() + 3600
	}

	updateAuthProfile(*p)
	return token, nil
}

// extractJSONPath traverses a parsed JSON value using a dot-notation path.
// Returns the string representation of the leaf value, or "" if the path
// does not exist or the leaf is not a scalar (string, number, bool).
//
// Examples:
//
//	extractJSONPath(resp, "access_token")    → "eyJ..."
//	extractJSONPath(resp, "data.token")      → "eyJ..."
//	extractJSONPath(resp, "expires_in")      → "3600"
func extractJSONPath(v interface{}, path string) string {
	parts := strings.SplitN(path, ".", 2)
	key := parts[0]

	obj, ok := v.(map[string]interface{})
	if !ok {
		return ""
	}
	val, exists := obj[key]
	if !exists {
		return ""
	}
	if len(parts) == 1 {
		switch t := val.(type) {
		case string:
			return t
		case float64:
			return strconv.FormatInt(int64(t), 10)
		case bool:
			return strconv.FormatBool(t)
		}
		return ""
	}
	return extractJSONPath(val, parts[1])
}

// parseLoginHeaders parses a multi-line "Key: Value\n..." string into a map.
// Lines that are empty or begin with '#' are ignored.
func parseLoginHeaders(raw string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			m[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
	return m
}

// loginHeaderRows splits LoginHeadersRaw into ordered key/value rows for the
// auth form, always returning at least one (blank) row.
func loginHeaderRows(raw string) []KVPair {
	var rows []KVPair
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			rows = append(rows, KVPair{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])})
		}
	}
	if len(rows) == 0 {
		rows = append(rows, KVPair{"", ""})
	}
	return rows
}

// loginHeadersFromForm joins the auth form's login_header_key[] /
// login_header_val[] rows back into the stored "Key: Value" per-line format.
// Rows with a blank key are skipped.
func loginHeadersFromForm(c *gin.Context) string {
	keys := c.PostFormArray("login_header_key[]")
	vals := c.PostFormArray("login_header_val[]")
	var lines []string
	for i, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || i >= len(vals) {
			continue
		}
		lines = append(lines, k+": "+strings.TrimSpace(vals[i]))
	}
	return strings.Join(lines, "\n")
}

// min returns the smaller of two ints. Used for safe body preview truncation.
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ── HTTP Handlers ──────────────────────────────────────────────────────────

// authPanelData returns the common template context for auth profile views.
// editID selects the profile loaded into the form; "" (or an unknown ID)
// renders a blank new-profile form.
func authPanelData(editID string) gin.H {
	edit, editing := getAuthProfile(editID)
	if !editing {
		edit = AuthProfile{LoginMethod: "POST", LoginBodyType: "json"}
	}
	return gin.H{
		"Profiles":     loadAuthProfiles(),
		"Edit":         edit,
		"Editing":      editing,
		"LoginHeaders": loginHeaderRows(edit.LoginHeadersRaw),
	}
}

// AuthProfilesPanelHandler handles GET /auth-profiles.
// Returns the auth profiles modal HTML (auth_profiles.html).
// The optional ?edit=<id> query loads that profile into the form for editing.
func AuthProfilesPanelHandler(c *gin.Context) {
	c.HTML(200, "auth_profiles.html", authPanelData(c.Query("edit")))
}

// AuthProfileCreateHandler handles POST /auth-profiles.
// Creates a new auth profile from form fields, or updates the existing one
// when the form carries an id. Fires authProfilesUpdated and re-renders the
// modal with the saved profile still loaded in the form.
func AuthProfileCreateHandler(c *gin.Context) {
	p := AuthProfile{
		Type:            "login",
		Name:            c.PostForm("name"),
		LoginMethod:     c.PostForm("login_method"),
		LoginURL:        c.PostForm("login_url"),
		LoginBodyType:   c.PostForm("login_body_type"),
		LoginBody:       c.PostForm("login_body"),
		LoginHeadersRaw: loginHeadersFromForm(c),
		TokenPath:       c.PostForm("token_path"),
		TokenHeaderName: c.PostForm("token_header_name"),
		TokenPrefix:     c.PostForm("token_prefix"),
		ExpiryPath:      c.PostForm("expiry_path"),
	}
	if p.Name == "" {
		p.Name = "Token API Profile"
	}
	if existing, ok := getAuthProfile(c.PostForm("id")); ok {
		// Keep identity; drop the cached token since the login config may have changed
		p.ID = existing.ID
		p.CreatedAt = existing.CreatedAt
		updateAuthProfile(p)
	} else {
		p = addAuthProfile(p)
	}
	c.Header("HX-Trigger", "authProfilesUpdated")
	c.HTML(200, "auth_profiles.html", authPanelData(p.ID))
}

// AuthProfileDeleteHandler handles DELETE /auth-profiles/:id.
// Deletes the profile and fires authProfilesUpdated to refresh the modal.
func AuthProfileDeleteHandler(c *gin.Context) {
	deleteAuthProfile(c.Param("id"))
	c.Header("HX-Trigger", "authProfilesUpdated")
	c.HTML(200, "auth_profiles.html", authPanelData(""))
}

// AuthProfilesOptionsHandler handles GET /auth-profiles/options.
// Returns <option> elements for the auth profile select in the request form.
// Route must be registered before /auth-profiles/:id to avoid routing conflicts.
func AuthProfilesOptionsHandler(c *gin.Context) {
	c.HTML(200, "auth_options.html", gin.H{"Profiles": loadAuthProfiles()})
}

// AuthProfileTestLoginHandler handles POST /auth-profiles/test-login.
// Fires a trial login with the provided config (not yet saved) and returns a
// JSON result indicating success or failure. On success, includes the first 40
// characters of the extracted token and its expiry timestamp.
//
// Response: {"ok": true, "token": "...", "inject_as": "Authorization: Bearer ...", "expires_at": 1234567890}
// Response: {"ok": false, "error": "..."}
func AuthProfileTestLoginHandler(c *gin.Context) {
	p := AuthProfile{
		LoginMethod:     c.PostForm("login_method"),
		LoginURL:        c.PostForm("login_url"),
		LoginBodyType:   c.PostForm("login_body_type"),
		LoginBody:       c.PostForm("login_body"),
		LoginHeadersRaw: loginHeadersFromForm(c),
		TokenPath:       c.PostForm("token_path"),
		TokenHeaderName: c.PostForm("token_header_name"),
		TokenPrefix:     c.PostForm("token_prefix"),
		ExpiryPath:      c.PostForm("expiry_path"),
	}

	token, err := getLoginToken(&p, false)
	if err != nil {
		c.JSON(200, gin.H{"ok": false, "error": err.Error()})
		return
	}

	headerName := p.TokenHeaderName
	if headerName == "" {
		headerName = "Authorization"
	}
	prefix := p.TokenPrefix
	if prefix == "" && strings.EqualFold(headerName, "authorization") {
		prefix = "Bearer "
	}

	c.JSON(200, gin.H{
		"ok":         true,
		"token":      token,
		"inject_as":  headerName + ": " + prefix + token[:min(len(token), 40)] + "…",
		"expires_at": p.ExpiresAt,
	})
}
