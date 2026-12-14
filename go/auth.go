package codexsub

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	Issuer       = "https://auth.openai.com"
	Discovery    = Issuer + "/.well-known/openid-configuration"
	ClientID     = "app_EMoamEEZ73f0CkXaXp7hrann" // Public identifier of the Codex client.
	DeviceURL    = Issuer + "/codex/device"
	DeviceAPI    = Issuer + "/api/accounts/deviceauth"
	TokenURL     = Issuer + "/oauth/token"
	BackendURL   = "https://chatgpt.com/backend-api/codex"
	AuthClaim    = "https://api.openai.com/auth"
	LoginTimeout = 15 * time.Minute
	// ConnectNeeded is the default message when a login no longer works.
	ConnectNeeded = "The ChatGPT login has lapsed; log in again."
)

var (
	userCodeRE  = regexp.MustCompile(`^[A-Z0-9-]{4,24}$`)
	accountIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	httpClient  = &http.Client{Timeout: 15 * time.Second}
)

// DeviceLogin is a started login: show UserCode and URL to the person.
type DeviceLogin struct {
	UserCode     string
	DeviceAuthID string
	Interval     time.Duration
	Deadline     time.Time
	URL          string
}

func stringValue(data map[string]any, name string, limit int) (string, error) {
	value, ok := data[name].(string)
	if !ok || value == "" || len(value) > limit {
		return "", authErr("OpenAI returned an invalid Codex login response.")
	}
	return value, nil
}

func decodeObject(resp *http.Response) (map[string]any, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, authErr("OpenAI could not complete the Codex sign-in request.")
	}
	var value map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&value); err != nil || value == nil {
		return nil, authErr("OpenAI returned an invalid Codex login response.")
	}
	return value, nil
}

func postJSON(ctx context.Context, target string, body any) (*http.Response, error) {
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(string(data)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return httpClient.Do(req)
}

func postForm(ctx context.Context, target string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return httpClient.Do(req)
}

// StartLogin asks OpenAI for a user code.
func StartLogin(ctx context.Context) (*DeviceLogin, error) {
	resp, err := postJSON(ctx, DeviceAPI+"/usercode", map[string]string{"client_id": ClientID})
	if err != nil {
		return nil, authErr("OpenAI sign-in is temporarily unavailable.")
	}
	data, err := decodeObject(resp)
	if err != nil {
		return nil, err
	}
	name := "usercode"
	if _, ok := data["user_code"]; ok {
		name = "user_code"
	}
	code, err := stringValue(data, name, 24)
	if err != nil {
		return nil, err
	}
	interval := 5
	switch v := data["interval"].(type) {
	case float64:
		interval = int(v)
	case string:
		fmt.Sscanf(v, "%d", &interval)
	}
	if !userCodeRE.MatchString(code) || interval < 0 || interval > 60 {
		return nil, authErr("OpenAI returned an invalid Codex sign-in code.")
	}
	id, err := stringValue(data, "device_auth_id", 1024)
	if err != nil {
		return nil, err
	}
	return &DeviceLogin{
		UserCode: code, DeviceAuthID: id, Interval: time.Duration(max(2, interval)) * time.Second,
		Deadline: time.Now().Add(LoginTimeout), URL: DeviceURL,
	}, nil
}

// CompleteLogin waits until the person entered the code; the token payload.
func CompleteLogin(ctx context.Context, login *DeviceLogin) (map[string]any, error) {
	ctx, cancel := context.WithDeadline(ctx, login.Deadline)
	defer cancel()
	var grant map[string]any
	for {
		resp, err := postJSON(ctx, DeviceAPI+"/token", map[string]string{
			"device_auth_id": login.DeviceAuthID, "user_code": login.UserCode,
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, authErr("The Codex sign-in code expired. Start the login again.")
			}
			return nil, authErr("OpenAI sign-in is temporarily unavailable.")
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			select {
			case <-ctx.Done():
				return nil, authErr("The Codex sign-in code expired. Start the login again.")
			case <-time.After(login.Interval):
			}
			continue
		}
		if grant, err = decodeObject(resp); err != nil {
			return nil, err
		}
		break
	}
	code, err := stringValue(grant, "authorization_code", 16384)
	if err != nil {
		return nil, err
	}
	verifier, err := stringValue(grant, "code_verifier", 16384)
	if err != nil {
		return nil, err
	}
	resp, err := postForm(ctx, TokenURL, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {ClientID},
		"redirect_uri": {Issuer + "/deviceauth/callback"},
		"code":         {code}, "code_verifier": {verifier},
	})
	if err != nil {
		return nil, authErr("OpenAI sign-in is temporarily unavailable.")
	}
	return decodeObject(resp)
}

// AccountClaims says who a Codex login belongs to, from its verified ID token.
type AccountClaims struct {
	Subject   string
	AccountID string
	Email     string
	PlanType  string
}

// ClaimsFrom reads the account fields of verified claims.
func ClaimsFrom(claims map[string]any) (AccountClaims, error) {
	fail := authErr("OpenAI account verification failed.")
	subject, err := stringValue(claims, "sub", 256)
	if err != nil {
		return AccountClaims{}, fail
	}
	provider, ok := claims[AuthClaim].(map[string]any)
	if !ok {
		return AccountClaims{}, fail
	}
	account, err := stringValue(provider, "chatgpt_account_id", 128)
	if err != nil || !accountIDRE.MatchString(account) {
		return AccountClaims{}, fail
	}
	out := AccountClaims{Subject: subject, AccountID: account}
	if email, ok := claims["email"].(string); ok && len(email) <= 320 {
		out.Email = email
	}
	if plan, ok := provider["chatgpt_plan_type"].(string); ok && len(plan) <= 64 {
		out.PlanType = plan
	}
	return out, nil
}

func fetchJSON(target string, v any) error {
	resp, err := httpClient.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

func jwksKeys() (map[string]*rsa.PublicKey, error) {
	var discovery struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := fetchJSON(Discovery, &discovery); err != nil {
		return nil, err
	}
	parsed, err := url.Parse(discovery.JWKSURI)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "auth.openai.com" {
		return nil, authErr("OpenAI published an unexpected authentication endpoint.")
	}
	var set struct {
		Keys []struct{ Kid, Kty, N, E string } `json:"keys"`
	}
	if err := fetchJSON(discovery.JWKSURI, &set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	return keys, nil
}

// VerifiedIDClaims checks token's signature against OpenAI's keys; its claims.
func VerifiedIDClaims(token string) (map[string]any, error) {
	keys, err := jwksKeys()
	if err != nil {
		var ae *AuthError
		if errors.As(err, &ae) {
			return nil, err
		}
		return nil, authErr("OpenAI's signing keys are unavailable.")
	}
	claims := jwt.MapClaims{}
	_, err = jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if key, ok := keys[kid]; ok {
			return key, nil
		}
		return nil, errors.New("unknown key")
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience(ClientID), jwt.WithIssuer(Issuer),
		jwt.WithExpirationRequired())
	if err != nil {
		return nil, authErr("ChatGPT account verification failed.")
	}
	return claims, nil
}

// VerifiedClaims says who the token payload belongs to, from its verified id_token.
func VerifiedClaims(payload map[string]any) (AccountClaims, error) {
	token, err := stringValue(payload, "id_token", 16384)
	if err != nil {
		return AccountClaims{}, authErr("OpenAI account verification failed.")
	}
	claims, err := VerifiedIDClaims(token)
	if err != nil {
		return AccountClaims{}, err
	}
	return ClaimsFrom(claims)
}

// TokenRecord is previous updated with the tokens in payload and their expiry.
func TokenRecord(payload, previous map[string]any) (map[string]any, error) {
	access, err := stringValue(payload, "access_token", 16384)
	if err != nil {
		return nil, err
	}
	merged := map[string]any{}
	for k, v := range previous {
		merged[k] = v
	}
	for k, v := range payload {
		merged[k] = v
	}
	refresh, err := stringValue(merged, "refresh_token", 16384)
	if err != nil {
		return nil, err
	}
	expires, ok := payload["expires_in"].(float64)
	if !ok || expires <= 0 || expires > 30*86400 {
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(access, claims); err != nil {
			return nil, authErr("OpenAI returned incomplete Codex credentials.")
		}
		exp, ok := claims["exp"].(float64)
		if !ok {
			return nil, authErr("OpenAI returned incomplete Codex credentials.")
		}
		expires = exp - float64(time.Now().Unix())
		if expires <= 0 || expires > 30*86400 {
			return nil, authErr("OpenAI returned expired Codex credentials.")
		}
	}
	out := map[string]any{}
	for k, v := range previous {
		out[k] = v
	}
	out["access_token"] = access
	out["refresh_token"] = refresh
	out["expires_at"] = float64(time.Now().UnixNano())/1e9 + expires
	return out, nil
}

// Refresh returns record with fresh tokens, or an AuthError(connectNeeded)
// when the login no longer works or now belongs to someone else.
func Refresh(ctx context.Context, record map[string]any, connectNeeded string,
	verify func(map[string]any) (AccountClaims, error)) (map[string]any, error) {
	token, _ := record["refresh_token"].(string)
	resp, err := postForm(ctx, TokenURL, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {ClientID}, "refresh_token": {token},
	})
	if err != nil {
		return nil, authErr("OpenAI sign-in is temporarily unavailable.")
	}
	if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 {
		resp.Body.Close()
		return nil, &AuthError{Message: connectNeeded}
	}
	payload, err := decodeObject(resp)
	if err != nil {
		return nil, err
	}
	if id, _ := payload["id_token"].(string); id != "" {
		claims, err := verify(payload)
		if err != nil || claims.Subject != record["subject"] || claims.AccountID != record["account_id"] {
			return nil, &AuthError{Message: connectNeeded}
		}
	}
	return TokenRecord(payload, record)
}
