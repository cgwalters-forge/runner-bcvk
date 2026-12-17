package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// Service is the part of GitHub the launcher uses. gitHub implements it; the
// tests use a fake.
type Service interface {
	// RunnerGroup returns the ID of an organization runner group, and
	// whether public repositories may use it.
	RunnerGroup(ctx context.Context, name string) (id int, allowsPublic bool, err error)
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	// RemoveRunner unregisters a runner. It fails with
	// scaleset.JobStillRunningError if the runner has a job.
	RemoveRunner(ctx context.Context, runnerID int64) error
	// Session opens a message session for a scale set.
	Session(ctx context.Context, scaleSetID int, owner string) (Session, error)
}

// Session is a scale set's message session.
type Session interface {
	listener.Client
	Close(ctx context.Context) error
}

// gitHub is the real Service.
type gitHub struct {
	*scaleset.Client
	jwt            scaleset.JWTProvider
	apiURL         string
	org            string
	installationID int64
	http           *http.Client
}

// newGitHub reads the App's key and builds a client. The key stays in memory.
func newGitHub(c *Config) (*gitHub, error) {
	signer, err := readPrivateKey(c.App.PrivateKeyPath)
	if err != nil {
		return nil, err
	}
	jwt := &scaleset.SignerJWTProvider{ClientID: c.App.ClientID, Signer: signer}
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: c.URL,
		InstallationID:  c.App.InstallationID,
		SystemInfo:      scaleset.SystemInfo{System: "runner-bcvk"},
	}, jwt)
	if err != nil {
		return nil, fmt.Errorf("creating the GitHub client: %w", err)
	}
	u, _ := url.Parse(c.URL) // validated by parseConfig
	return &gitHub{
		Client:         client,
		jwt:            jwt,
		apiURL:         apiURL(u),
		org:            c.org,
		installationID: c.App.InstallationID,
		http:           http.DefaultClient,
	}, nil
}

// readPrivateKey reads a PEM RSA key, in PKCS #1 as GitHub hands it out or
// PKCS #8. Errors name the file, never its content.
func readPrivateKey(path string) (crypto.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the App's private key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block in the App's private key", path)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: the App's private key is neither PKCS #1 nor PKCS #8 RSA", path)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s: the App's private key cannot sign", path)
	}
	return signer, nil
}

// apiURL is GitHub's REST API for a configuration URL, as scaleset derives it.
func apiURL(u *url.URL) string {
	host := strings.ToLower(u.Host)
	switch {
	case host == "github.com" || host == "www.github.com":
		return "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		return "https://api." + host
	default:
		return u.Scheme + "://" + u.Host + "/api/v3"
	}
}

func (g *gitHub) Session(ctx context.Context, scaleSetID int, owner string) (Session, error) {
	return g.MessageSessionClient(ctx, scaleSetID, owner)
}

// RunnerGroup takes the ID from the Actions service, which the scale set API
// expects, and the visibility from the REST API, which only it reports.
func (g *gitHub) RunnerGroup(ctx context.Context, name string) (int, bool, error) {
	group, err := g.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, false, fmt.Errorf("looking up runner group %q: %w", name, err)
	}
	allowsPublic, err := g.allowsPublic(ctx, name)
	if err != nil {
		return 0, false, fmt.Errorf("checking runner group %q: %w", name, err)
	}
	return group.ID, allowsPublic, nil
}

// allowsPublic reports whether public repositories may use the organization
// runner group, true if GitHub leaves the field out.
func (g *gitHub) allowsPublic(ctx context.Context, name string) (bool, error) {
	token, err := g.installationToken(ctx)
	if err != nil {
		return false, err
	}
	for page := 1; ; page++ {
		var list struct {
			TotalCount   int `json:"total_count"`
			RunnerGroups []struct {
				Name                     string `json:"name"`
				AllowsPublicRepositories *bool  `json:"allows_public_repositories"`
			} `json:"runner_groups"`
		}
		path := fmt.Sprintf("/orgs/%s/actions/runner-groups?per_page=100&page=%d", url.PathEscape(g.org), page)
		if err := g.do(ctx, http.MethodGet, path, "token "+token, nil, http.StatusOK, &list); err != nil {
			return false, err
		}
		for _, group := range list.RunnerGroups {
			if group.Name == name {
				return group.AllowsPublicRepositories == nil || *group.AllowsPublicRepositories, nil
			}
		}
		if len(list.RunnerGroups) == 0 || page*100 >= list.TotalCount {
			return false, fmt.Errorf("organization %s has no runner group %q", g.org, name)
		}
	}
}

// installationToken asks for a token that can only read the organization's
// self-hosted runners.
func (g *gitHub) installationToken(ctx context.Context) (string, error) {
	jwt, err := g.jwt.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("signing the App's JWT: %w", err)
	}
	body := []byte(`{"permissions": {"organization_self_hosted_runners": "read"}}`)
	var resp struct {
		Token string `json:"token"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", g.installationID)
	if err := g.do(ctx, http.MethodPost, path, "Bearer "+jwt, body, http.StatusCreated, &resp); err != nil {
		return "", fmt.Errorf("getting an installation token: %w", err)
	}
	if resp.Token == "" {
		return "", errors.New("getting an installation token: the response has none")
	}
	return resp.Token, nil
}

// do makes a REST request. Errors carry the method, path and status only.
func (g *gitHub) do(ctx context.Context, method, path, auth string, body []byte, want int, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, g.apiURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", auth)
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decoding the response: %w", method, path, err)
	}
	return nil
}
