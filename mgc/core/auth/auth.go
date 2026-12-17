package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/MagaluCloud/magalu/mgc/core"
	"github.com/MagaluCloud/magalu/mgc/core/config"
	mgcHttpPkg "github.com/MagaluCloud/magalu/mgc/core/http"
	"github.com/MagaluCloud/magalu/mgc/core/profile_manager"

	"github.com/golang-jwt/jwt/v5"
	"github.com/invopop/yaml"
	"golang.org/x/sync/singleflight"
)

const (
	minRetryWait    = 1 * time.Second
	maxRetryWait    = 10 * time.Second
	maxRetryCount   = 5
	refreshGroupKey = "refreshToken"
	authFilename    = "auth.yaml"
)

var retrySleep = time.Sleep

type SecurityMethod int

const (
	BearerToken SecurityMethod = iota
	APIKey
	XTenantID
)

func (s SecurityMethod) String() string {
	switch s {
	case BearerToken:
		return "bearerauth"
	case APIKey:
		return "apikeyauth"
	case XTenantID:
		return "xaasauth"
	}
	return ""
}

// contextKey is an unexported type for keys defined in this package.
// This prevents collisions with keys defined in other packages.
type contextKey string

type LoginResult struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type validationResult struct {
	Active bool `json:"active"`
}

type ConfigResult struct {
	AccessToken     string `json:"access_token"`
	RefreshToken    string `json:"refresh_token"`
	AccessKeyId     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	CurrentEnv      string `json:"current_environment"`
}

type Config struct {
	ClientId              string
	ObjectStoreScopeIDs   []string
	PublicClientsScopeIDs map[string]string
	RedirectUri           string
	LoginUrl              string
	TokenUrl              string
	ValidationUrl         string
	RefreshUrl            string
	TenantsListUrl        string
	TokenExchangeUrl      string
	ApiKeysUrlV1          string
	ApiKeysUrlV2          string
	PublicClientsUrl      string
	ClientsV2Url          string
}

type Authenticator interface {
	AccessToken(ctx context.Context) (string, error)
	SetTokens(token *LoginResult) error
	RefreshAccessToken(ctx context.Context) (string, error)
	ValidateAccessToken(ctx context.Context) error
	CodeChallengeToURL(scopes core.Scopes) (*url.URL, error)
	RequestAuthTokenWithAuthorizationCode(ctx context.Context, authCode string) error
	ListTenants(ctx context.Context) ([]*Tenant, error)
	SelectTenant(ctx context.Context, id string, scopes core.ScopesString) (*TokenExchangeResult, error)
	CurrentTenant(ctx context.Context) (*Tenant, error)
	CurrentTenantID() (string, error)
	SetScopes(ctx context.Context, scopes core.Scopes) (*TokenExchangeResult, error)
	CurrentScopes() (core.Scopes, error)
	CurrentScopesString() (core.ScopesString, error)
	ApiKey(ctx context.Context) (string, error)
	SetAPIKey(apiKey string) error
	AccessKeyPair() (accessKeyId, secretAccessKey string)
	SetAccessKey(id string, key string) error
	UnsetAccessKey() error
	XTenantID(ctx context.Context) (string, error)
	SetXTenantID(tenantId string) error
	Logout() error
	GetConfig() Config
	CurrentSecurityMethod() string
}

type Auth struct {
	// This Client should not have Access Token auto-refresh in transports, as it will
	// be used in the request to auto-refresh the token. For requests that need the
	// auto-refresh functionality, like Tenant operations, for example, mgcHttpPkg.ClientFromContext
	// should be used instead
	httpClient            *http.Client
	profileManager        *profile_manager.ProfileManager
	configMap             map[string]Config
	accessToken           string
	refreshToken          string
	accessKeyId           string
	secretAccessKey       string
	codeVerifier          *codeVerifier
	group                 singleflight.Group
	mgcConfig             *config.Config
	apiKey                string
	currentSecurityMethod string
	xTenantID             string
}

type Tenant struct {
	UUID        string `json:"uuid"`
	Name        string `json:"legal_name"`
	Email       string `json:"email"`
	IsManaged   bool   `json:"is_managed"`
	IsDelegated bool   `json:"is_delegated"`
}

type tenantResult struct {
	AccessToken  string `json:"access_token"`
	CreatedAt    int    `json:"created_at"`
	ExpiresIn    int    `json:"expires_in"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	TokenType    string `json:"scope_type"`
}

type TokenExchangeResult struct {
	TenantID     string    `json:"uuid"`
	CreatedAt    core.Time `json:"created_at"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Scope        []string  `json:"scope"`
}

type accessTokenClaims struct {
	jwt.RegisteredClaims
	TenantIDWithType string            `json:"tenant"`
	ScopesStr        core.ScopesString `json:"scope"`
}

type FailedRefreshAccessToken struct {
	Message string
}

type APIKeyParameters struct {
	Key string
}

type APIKeyParametersList interface {
	GetAPIKey() string
}

type XTenantIDParameters struct {
	Key string
}

type XTenantIDParametersList interface {
	GetXTenantID() string
}

func (e FailedRefreshAccessToken) Error() string {
	return e.Message
}

// SessionExpiredError means the auth server rejected the refresh token, so only
// a new login recovers. It renders like any HTTP error, but the server's generic
// payload is replaced by that instruction; the original stays in Cause.
type SessionExpiredError struct {
	Cause *mgcHttpPkg.IdentifiableHttpError
}

func (e *SessionExpiredError) Error() string {
	httpErr := *e.Cause.HttpError
	httpErr.Payload = []byte("session expired or revoked, run 'mgc auth login' to sign in again")
	display := *e.Cause
	display.HttpError = &httpErr
	return display.Error()
}

func (e *SessionExpiredError) Unwrap() error {
	return e.Cause
}

var authKey contextKey = "github.com/MagaluCloud/magalu/mgc/core/Authentication"

func NewContext(parentCtx context.Context, auth *Auth) context.Context {
	return context.WithValue(parentCtx, authKey, auth)
}
func FromContext(ctx context.Context) *Auth {
	a, _ := ctx.Value(authKey).(*Auth)
	return a
}

func New(
	configMap map[string]Config, client *http.Client, profileManager *profile_manager.ProfileManager,
	mgcConfig *config.Config,
) *Auth {
	newAuth := Auth{
		httpClient:     client,
		configMap:      configMap,
		codeVerifier:   nil,
		profileManager: profileManager,
		mgcConfig:      mgcConfig,
	}
	newAuth.InitTokensFromFile()

	return &newAuth
}

func (a *Auth) GetConfig() Config {
	var env string
	err := a.mgcConfig.Get("env", &env)
	if err != nil {
		logger().Debugw(
			"getConfig couldn't get 'env' from config",
		)
		return a.configMap["default"]
	}

	c, ok := a.configMap[env]
	if !ok {
		logger().Debugw("getConfig couldn't find a valid config to the env", "env", env)
		return a.configMap["default"]
	}
	return c
}

/*
Returns the current user access token.
If token is empty, we might still have refresh token, try getting a new one.
It will either fail with error or return a valid non-empty access token
*/
func (o *Auth) AccessToken(ctx context.Context) (string, error) {
	if o.accessToken == "" {
		return o.RefreshAccessToken(ctx)
	}

	claims, err := o.currentAccessTokenClaims()
	if err != nil || time.Now().After(claims.ExpiresAt.Time) {
		return o.RefreshAccessToken(ctx)
	}

	return o.accessToken, nil
}

// AccessTokenExpiresAt returns the expiry (the "exp" claim) of the current access token.
// It reads the token without verifying it. Like AccessToken, it expects the "exp" claim.
func (o *Auth) AccessTokenExpiresAt() (time.Time, error) {
	claims, err := o.currentAccessTokenClaims()
	if err != nil {
		return time.Time{}, err
	}
	return claims.ExpiresAt.Time, nil
}

func (o *Auth) ApiKey(ctx context.Context) (string, error) {
	if o.apiKey == "" {
		return "", fmt.Errorf("API Key not set")
	}
	return o.apiKey, nil
}

func (o *Auth) XTenantID(ctx context.Context) (string, error) {
	if o.xTenantID == "" {
		return "", fmt.Errorf("x Tenant ID not set")
	}
	return o.xTenantID, nil
}

func (o *Auth) BuiltInScopes() core.Scopes {
	return core.Scopes{
		"openid",
		"cpo:read",
		"cpo:write",
	}
}

func (o *Auth) RedirectUri() string {
	return o.GetConfig().RedirectUri
}

func (o *Auth) TenantsListUrl() string {
	return o.GetConfig().TenantsListUrl
}

func (o *Auth) TokenExchangeUrl() string {
	return o.GetConfig().TokenExchangeUrl
}

func (o *Auth) currentAccessTokenClaims() (*accessTokenClaims, error) {
	if o.accessToken == "" {
		return &accessTokenClaims{}, nil
	}

	tokenClaims := &accessTokenClaims{}
	tokenParser := jwt.NewParser()

	_, _, err := tokenParser.ParseUnverified(o.accessToken, tokenClaims)
	if err != nil {
		return nil, err
	}

	return tokenClaims, nil
}

func (o *Auth) CurrentTenantID() (string, error) {
	claims, err := o.currentAccessTokenClaims()
	if err != nil {
		return "", err
	}

	tenantId := claims.TenantIDWithType
	// Dot is a separator, Tenant will be <TenantType>.<ID>. We only want the ID
	if dotIndex := strings.Index(tenantId, "."); dotIndex != -1 {
		tenantId = tenantId[dotIndex+1:]
	}
	return tenantId, nil
}

func (o *Auth) CurrentTenant(ctx context.Context) (*Tenant, error) {
	currentTenantId, err := o.CurrentTenantID()
	if err != nil {
		return nil, err
	}

	tenants, err := o.ListTenants(ctx)
	if err != nil || len(tenants) == 0 {
		logger().Warnw("Failed to get detailed info about Tenant, returning only ID", "err", err)
		return &Tenant{UUID: currentTenantId}, nil
	}

	for _, tenant := range tenants {
		if tenant.UUID == currentTenantId {
			return tenant, nil
		}
	}

	logger().Warnw(
		"Tenant ID present in Access Token is not present in the list of Tenants",
		"id", currentTenantId,
		"allTenants", tenants,
	)
	return nil, fmt.Errorf("unable to find Tenant in Tenant list that matches the current Tenant ID - %s", currentTenantId)
}

func (o *Auth) CurrentScopesString() (core.ScopesString, error) {
	claims, err := o.currentAccessTokenClaims()
	if err != nil {
		return "", err
	}

	return claims.ScopesStr, nil
}

func (o *Auth) CurrentScopes() (core.Scopes, error) {
	scopesStr, err := o.CurrentScopesString()
	if err != nil {
		return nil, err
	}

	return scopesStr.AsScopes(), nil
}

func (o *Auth) AccessKeyPair() (accessKeyId, secretAccessKey string) {
	//used by terraform - mgc/terraform-provider-mgc/internal/provider/provider.go - yeap, we need improve it
	if tempKeyPair := o.mgcConfig.GetTempKeyPair("apikey"); tempKeyPair != nil {
		return tempKeyPair.KeyID, tempKeyPair.KeySecret
	}
	return o.accessKeyId, o.secretAccessKey
}

func (o *Auth) CurrentSecurityMethod() string {
	return o.currentSecurityMethod
}

func (o *Auth) SetTokens(token *LoginResult) error {
	// Always update the tokens, this way the user can assume the Auth object is
	// up-to-date after this function, even in case of a persistance error
	o.accessToken = token.AccessToken
	o.refreshToken = token.RefreshToken

	return o.writeCurrentConfig()
}

func (o *Auth) Logout() error {
	o.accessKeyId = ""
	o.secretAccessKey = ""
	o.apiKey = ""
	o.accessToken = ""
	o.refreshToken = ""
	return o.writeCurrentConfig()
}

func (o *Auth) SetAccessKey(id string, key string) error {
	o.accessKeyId = id
	o.secretAccessKey = key
	return o.writeCurrentConfig()
}

func (o *Auth) UnsetAccessKey() error {
	o.accessKeyId = ""
	o.secretAccessKey = ""
	return o.writeCurrentConfig()
}

func (o *Auth) SetAPIKey(apiKey string) error {
	err := o.setCurrentSecurityMethod(APIKey)
	if err != nil {
		return err
	}
	o.apiKey = apiKey
	return o.writeCurrentConfig()
}

func (o *Auth) SetXTenantID(tenantId string) error {
	err := o.setCurrentSecurityMethod(XTenantID)
	if err != nil {
		return err
	}
	o.xTenantID = tenantId
	return o.writeCurrentConfig()
}

// SetCurrentSecurityMethod informs auth what method will be used.
// The possibles methods include "bearer_token" and "api_key".
func (o *Auth) setCurrentSecurityMethod(securityMethod SecurityMethod) error {
	if securityMethod.String() == "" {
		return fmt.Errorf("unsupported security method")
	}
	o.currentSecurityMethod = securityMethod.String()

	return o.writeCurrentConfig()
}

func (o *Auth) writeCurrentConfig() error {
	authResult := &ConfigResult{}
	authResult.AccessToken = o.accessToken
	authResult.RefreshToken = o.refreshToken
	authResult.AccessKeyId = o.accessKeyId
	authResult.SecretAccessKey = o.secretAccessKey
	return o.writeConfigFile(authResult)
}

func (o *Auth) InitTokensFromFile() {
	authResult, _ := o.readConfigFile()
	if authResult != nil {
		o.accessToken = authResult.AccessToken
		o.refreshToken = authResult.RefreshToken
		o.accessKeyId = authResult.AccessKeyId
		o.secretAccessKey = authResult.SecretAccessKey
	}

	if envVal := os.Getenv("MGC_ACCESS_TOKEN"); envVal != "" {
		o.accessToken = envVal
	}
}

func (o *Auth) CodeChallengeToURL(scopes core.Scopes) (*url.URL, error) {
	config := o.GetConfig()
	loginUrl, err := url.Parse(config.LoginUrl)
	if err != nil {
		return nil, err
	}
	codeVerifier, err := newVerifier()
	o.codeVerifier = codeVerifier
	if err != nil {
		return nil, err
	}

	query := loginUrl.Query()
	query.Add("response_type", "code")
	query.Add("client_id", config.ClientId)
	query.Add("redirect_uri", config.RedirectUri)
	query.Add("code_challenge", o.codeVerifier.CodeChallengeS256())
	query.Add("code_challenge_method", "S256")
	query.Add("scope", string(scopes.AsScopesString()))
	query.Add("choose_tenants", "true")

	loginUrl.RawQuery = query.Encode()

	return loginUrl, nil
}

/** Creates a new request access token from authorization code request, be
 * mindful that the code verifier used in this request come from the last call
 * of `CodeChallengeToUrl` method. */
func (o *Auth) RequestAuthTokenWithAuthorizationCode(ctx context.Context, authCode string) error {
	if o.codeVerifier == nil {
		logger().Errorw("no code verification provided")
		return fmt.Errorf("no code verification provided, first execute a code challenge request")
	}
	config := o.GetConfig()
	data := url.Values{}
	data.Set("client_id", config.ClientId)
	data.Set("redirect_uri", config.RedirectUri)
	data.Set("grant_type", "authorization_code")
	data.Set("code", authCode)
	data.Set("code_verifier", o.codeVerifier.value)

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, config.TokenUrl, strings.NewReader(data.Encode()))
	r.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	if err != nil {
		return err
	}

	logger().Infow("Will send request for Auth Code", "authCode", authCode)
	resp, err := o.httpClient.Do(r)
	if err != nil || resp.StatusCode != http.StatusOK {
		if err == nil {
			return fmt.Errorf("bad response from auth server, status %d", resp.StatusCode)
		}
		return err
	}

	var result LoginResult
	defer resp.Body.Close()
	if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}

	if err = o.SetTokens(&result); err != nil {
		return err
	}

	return nil
}

func (o *Auth) ValidateAccessToken(ctx context.Context) error {
	r, err := o.newValidateAccessTokenRequest(ctx)
	if err != nil {
		return err
	}

	resp, err := o.httpClient.Do(r)
	if err != nil {
		return fmt.Errorf("could not validate Access Token: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return mgcHttpPkg.NewHttpErrorFromResponse(resp, r)
	}

	var result validationResult
	defer resp.Body.Close()
	if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}

	if !result.Active {
		_, err := o.RefreshAccessToken(ctx)
		return err
	}

	return nil
}

func (o *Auth) newValidateAccessTokenRequest(ctx context.Context) (*http.Request, error) {
	config := o.GetConfig()
	data := url.Values{}
	data.Set("client_id", config.ClientId)
	data.Set("token_hint", "access_token")
	data.Set("token", o.accessToken)

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, config.ValidationUrl, strings.NewReader(data.Encode()))
	r.Header.Add("Content-Type", "application/x-www-form-urlencoded")

	return r, err
}

func (o *Auth) RefreshAccessToken(ctx context.Context) (string, error) {
	_, err, _ := o.group.Do(refreshGroupKey, func() (any, error) {
		return o.doRefreshAccessToken(ctx)
	})
	if err != nil {
		return "", err
	}
	return o.accessToken, nil
}

func (o *Auth) doRefreshAccessToken(ctx context.Context) (string, error) {
	var err error
	var r *http.Request
	var resp *http.Response

	for i := 0; i < maxRetryCount; i++ {
		// Each attempt consumes the request body, so the request can't be reused.
		r, err = o.newRefreshAccessTokenRequest(ctx)
		if err != nil {
			return "", err
		}

		resp, err = o.httpClient.Do(r)
		if err != nil {
			if i == maxRetryCount-1 {
				break
			}
			wait := mgcHttpPkg.DefaultBackoff(minRetryWait, maxRetryWait, i, resp)
			fmt.Printf("Refresh access token failed, retrying in %s\n", wait)
			retrySleep(wait)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			httpErr := mgcHttpPkg.NewHttpErrorFromResponse(resp, r)
			if isInvalidGrant(httpErr.HttpError) {
				logger().Debugw("refresh token rejected", "error", httpErr)
				return "", &SessionExpiredError{Cause: httpErr}
			}
			return "", httpErr
		}

		var result LoginResult
		defer resp.Body.Close()
		if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return "", err
		}
		if err = o.SetTokens(&result); err != nil {
			return "", err
		} else {
			return o.accessToken, nil
		}
	}

	msg := fmt.Sprintf("failed to refresh access token: %v", err)
	return o.accessToken, FailedRefreshAccessToken{Message: msg}
}

func (o *Auth) newRefreshAccessTokenRequest(ctx context.Context) (*http.Request, error) {
	if o.refreshToken == "" {
		return nil, fmt.Errorf("RefreshToken is not set")
	}

	config := o.GetConfig()
	data := url.Values{}
	data.Set("client_id", config.ClientId)
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", o.refreshToken)

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, config.RefreshUrl, strings.NewReader(data.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	return r, err
}

// invalid_grant (RFC 6749, section 5.2) means the server no longer accepts the
// refresh token; only a new login recovers from it.
func isInvalidGrant(e *mgcHttpPkg.HttpError) bool {
	var body struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(e.Payload, &body) == nil && body.Error == "invalid_grant"
}

func (o *Auth) readConfigFile() (*ConfigResult, error) {
	var result ConfigResult
	authFile, err := o.profileManager.Current().Read(authFilename)
	if err != nil {
		logger().Debugw("unable to read from auth configuration file", "error", err)
		return nil, err
	}

	err = yaml.Unmarshal(authFile, &result)
	if err != nil {
		logger().Warnw("bad format auth configuration file", "error", err)
		return nil, err
	}

	return &result, nil
}

func (o *Auth) writeConfigFile(result *ConfigResult) error {
	yamlData, err := yaml.Marshal(result)
	if err != nil {
		logger().Warn("unable to persist auth data", "error", err)
		return err
	}

	return o.profileManager.Current().Write(authFilename, yamlData)
}

func (o *Auth) ListTenants(ctx context.Context) ([]*Tenant, error) {
	httpClient := o.AuthenticatedHttpClientFromContext(ctx)
	if httpClient == nil {
		return nil, fmt.Errorf("programming error: unable to get HTTP Client from context")
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, o.GetConfig().TenantsListUrl, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, mgcHttpPkg.NewHttpErrorFromResponse(resp, r)
	}

	defer resp.Body.Close()
	var result []*Tenant
	if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return result, nil
}

func (o *Auth) SelectTenant(ctx context.Context, id string, scopes core.ScopesString) (
	*TokenExchangeResult, error,
) {
	return o.runTokenExchange(ctx, id, scopes)
}

func (o *Auth) SetScopes(ctx context.Context, scopes core.Scopes) (*TokenExchangeResult, error) {
	currentTenantId, err := o.CurrentTenantID()
	if err != nil {
		return nil, fmt.Errorf("unable to get current tenant ID: %w", err)
	}
	return o.runTokenExchange(ctx, currentTenantId, scopes.AsScopesString())
}

func (o *Auth) runTokenExchange(
	ctx context.Context, tenantId string, scopes core.ScopesString,
) (*TokenExchangeResult, error) {
	httpClient := o.AuthenticatedHttpClientFromContext(ctx)
	if httpClient == nil {
		return nil, fmt.Errorf("programming error: unable to get HTTP Client from context")
	}

	data := map[string]any{
		"tenant": tenantId,
		"scopes": scopes,
	}
	jsonData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	bodyReader := bytes.NewReader(jsonData)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, o.TokenExchangeUrl(), bodyReader)
	r.Header.Set("Content-Type", "application/json")

	if err != nil {
		return nil, err
	}

	resp, err := httpClient.Do(r)
	if err != nil {
		return nil, err
	}

	defer r.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, mgcHttpPkg.NewHttpErrorFromResponse(resp, r)
	}

	payload := &tenantResult{}
	if err = json.NewDecoder(resp.Body).Decode(payload); err != nil {
		return nil, err
	}

	err = o.SetTokens(&LoginResult{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
	})
	if err != nil {
		return nil, err
	}

	createdAt := core.Time(time.Unix(int64(payload.CreatedAt), 0))

	return &TokenExchangeResult{
		AccessToken:  payload.AccessToken,
		CreatedAt:    createdAt,
		TenantID:     tenantId,
		RefreshToken: payload.RefreshToken,
		Scope:        strings.Split(payload.Scope, " "),
	}, nil
}
