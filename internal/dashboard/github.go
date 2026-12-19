package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// GitHub OAuth is a "connect my account" convenience for an already logged
// in dashboard admin, not an alternative login mechanism: its token is
// stored once, server-side, as a well-known Secret rather than per-session,
// matching the dashboard's existing single-admin model.
const (
	githubTokenSecretNamespace = "default"
	githubTokenSecretName      = "nimbuscore-github-token"
	githubStatePurpose         = "github-oauth"
	githubStateTTL             = 10 * time.Minute
	githubMaxRepoPages         = 2 // 100 per page: up to 200 repos
)

type githubOAuth struct {
	clientID     string
	clientSecret string
	secretSvc    v1.SecretServiceServer
	sess         *sessionAuth
	httpClient   *http.Client
}

func newGithubOAuth(clientID, clientSecret string, secretSvc v1.SecretServiceServer, sess *sessionAuth) *githubOAuth {
	return &githubOAuth{
		clientID:     clientID,
		clientSecret: clientSecret,
		secretSvc:    secretSvc,
		sess:         sess,
		httpClient:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (gh *githubOAuth) configured() bool {
	return gh != nil && gh.clientID != "" && gh.clientSecret != ""
}

func (gh *githubOAuth) storedToken(ctx context.Context) (string, bool) {
	if gh == nil || gh.secretSvc == nil {
		return "", false
	}
	secret, err := gh.secretSvc.GetSecret(ctx, &v1.GetSecretRequest{
		Namespace: githubTokenSecretNamespace,
		Name:      githubTokenSecretName,
	})
	if err != nil {
		return "", false
	}
	token := string(secret.GetData()["token"])
	return token, token != ""
}

func callbackURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/auth/github/callback"
}

func (gh *githubOAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !gh.configured() {
		http.Error(w, "GitHub OAuth is not configured on this server", http.StatusNotImplemented)
		return
	}
	state := gh.sess.signState(githubStatePurpose, githubStateTTL)
	authorizeURL := "https://github.com/login/oauth/authorize?" + url.Values{
		"client_id":    {gh.clientID},
		"redirect_uri": {callbackURL(r)},
		"scope":        {"repo"},
		"state":        {state},
	}.Encode()
	http.Redirect(w, r, authorizeURL, http.StatusFound)
}

func (gh *githubOAuth) handleCallback(w http.ResponseWriter, r *http.Request) {
	if !gh.configured() {
		http.Error(w, "GitHub OAuth is not configured on this server", http.StatusNotImplemented)
		return
	}
	if !gh.sess.verifyState(githubStatePurpose, r.URL.Query().Get("state")) {
		log.Printf("dashboard: github oauth callback: invalid or expired state")
		http.Error(w, "invalid or expired state", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		log.Printf("dashboard: github oauth callback: missing code (error=%q)", r.URL.Query().Get("error"))
		http.Error(w, "missing code", http.StatusBadRequest)
		return
	}

	token, err := gh.exchangeCode(r.Context(), code, callbackURL(r))
	if err != nil {
		log.Printf("dashboard: github oauth callback: token exchange failed: %v", err)
		http.Error(w, "github token exchange failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	if _, err := gh.secretSvc.CreateSecret(r.Context(), &v1.CreateSecretRequest{
		Secret: &v1.Secret{
			Metadata: &v1.ObjectMeta{Namespace: githubTokenSecretNamespace, Name: githubTokenSecretName},
			Data:     map[string][]byte{"token": []byte(token)},
		},
	}); err != nil {
		log.Printf("dashboard: github oauth callback: store token failed: %v", err)
		http.Error(w, "store github token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("dashboard: github oauth: connected successfully")
	http.Redirect(w, r, "/", http.StatusFound)
}

func (gh *githubOAuth) exchangeCode(ctx context.Context, code, redirectURI string) (string, error) {
	form := url.Values{
		"client_id":     {gh.clientID},
		"client_secret": {gh.clientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := gh.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if body.Error != "" {
		return "", fmt.Errorf("%s: %s", body.Error, body.ErrorDesc)
	}
	if body.AccessToken == "" {
		return "", fmt.Errorf("no access_token in response")
	}
	return body.AccessToken, nil
}

type githubRepo struct {
	Name          string `json:"name"`
	FullName      string `json:"fullName"`
	CloneURL      string `json:"cloneUrl"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"defaultBranch"`
}

type githubReposResponse struct {
	Configured bool         `json:"configured"`
	Connected  bool         `json:"connected"`
	Repos      []githubRepo `json:"repos,omitempty"`
}

func (gh *githubOAuth) handleRepos(w http.ResponseWriter, r *http.Request) {
	resp := githubReposResponse{Configured: gh.configured()}
	token, ok := gh.storedToken(r.Context())
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp) //nolint:errcheck
		return
	}

	repos, err := gh.fetchRepos(r.Context(), token)
	if err != nil {
		http.Error(w, "list github repos: "+err.Error(), http.StatusBadGateway)
		return
	}
	resp.Connected = true
	resp.Repos = repos

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp) //nolint:errcheck
}

func (gh *githubOAuth) fetchRepos(ctx context.Context, token string) ([]githubRepo, error) {
	var all []githubRepo
	for page := 1; page <= githubMaxRepoPages; page++ {
		apiURL := fmt.Sprintf(
			"https://api.github.com/user/repos?per_page=100&page=%d&sort=updated&affiliation=owner,collaborator,organization_member",
			page,
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Accept", "application/vnd.github+json")

		resp, err := gh.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			return nil, fmt.Errorf("github api returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}

		var items []struct {
			Name          string `json:"name"`
			FullName      string `json:"full_name"`
			CloneURL      string `json:"clone_url"`
			Private       bool   `json:"private"`
			DefaultBranch string `json:"default_branch"`
		}
		err = json.NewDecoder(resp.Body).Decode(&items)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			all = append(all, githubRepo{
				Name:          it.Name,
				FullName:      it.FullName,
				CloneURL:      it.CloneURL,
				Private:       it.Private,
				DefaultBranch: it.DefaultBranch,
			})
		}
		if len(items) < 100 {
			break
		}
	}
	sort.Slice(all, func(i, j int) bool { return strings.ToLower(all[i].FullName) < strings.ToLower(all[j].FullName) })
	return all, nil
}

func (gh *githubOAuth) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, _ = gh.secretSvc.DeleteSecret(r.Context(), &v1.DeleteSecretRequest{
		Namespace: githubTokenSecretNamespace,
		Name:      githubTokenSecretName,
	})
	w.WriteHeader(http.StatusNoContent)
}
