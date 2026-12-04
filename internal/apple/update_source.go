package apple

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/gitwork"
)

const (
	// UpdateRepo and UpdateBranch are the only source an update candidate may come from.
	UpdateRepo   = "mofua-suki/issue-desk-worker"
	UpdateBranch = "trunk"

	updateSourceResponseLimit = 1 << 20
)

// UpdateSourceConfig is the existing Gitea connection and read credential.
type UpdateSourceConfig struct {
	BaseURL   string
	TokenFile string
	// HTTP overrides the transport; its redirects are always refused.
	HTTP *http.Client
}

// UpdateRequest is what a caller asks for. Only the fixed repository and its
// trunk are accepted; every other field must stay empty or equal the verified value.
type UpdateRequest struct {
	Repo, Ref, SHA string
	// URL, Archive and Command exist so that they can be refused: an update
	// never takes a source address, a supplied archive or a command.
	URL, Archive, Command string
}

// UpdateSource is the verified trunk commit handed to the build step.
type UpdateSource struct {
	Repo, Branch, SHA string
}

// HandOffUpdateSource verifies the source and calls next with it only on
// success. A rejected request never reaches next.
func HandOffUpdateSource(ctx context.Context, cfg UpdateSourceConfig, req UpdateRequest, next func(UpdateSource) error) error {
	source, err := ResolveUpdateSource(ctx, cfg, req)
	if err != nil {
		return err
	}
	return next(source)
}

// ResolveUpdateSource confirms over authenticated HTTPS that the fixed
// repository is the one served and returns the current trunk commit.
func ResolveUpdateSource(ctx context.Context, cfg UpdateSourceConfig, req UpdateRequest) (UpdateSource, error) {
	if req.URL != "" || req.Archive != "" || req.Command != "" {
		return UpdateSource{}, errors.New("更新元の URL・アーカイブ・コマンドは指定できません")
	}
	if req.Repo != "" && req.Repo != UpdateRepo {
		return UpdateSource{}, errors.New("更新元は固定リポジトリだけです")
	}
	if req.Ref != "" && req.Ref != UpdateBranch {
		return UpdateSource{}, errors.New("更新元はマージ済みの trunk だけです")
	}
	if req.SHA != "" && !gitwork.ValidSHA(req.SHA) {
		return UpdateSource{}, errors.New("更新元の SHA の形式が不正です")
	}
	base, err := secureUpdateBase(cfg.BaseURL)
	if err != nil {
		return UpdateSource{}, err
	}
	token, err := gitea.ReadToken(cfg.TokenFile)
	if err != nil {
		return UpdateSource{}, err
	}
	client := updateHTTPClient(cfg.HTTP)

	var repo struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Fork          bool   `json:"fork"`
		Mirror        bool   `json:"mirror"`
		Empty         bool   `json:"empty"`
	}
	if err := updateGet(ctx, client, base, token, "/repos/"+UpdateRepo, &repo); err != nil {
		return UpdateSource{}, err
	}
	if repo.FullName != UpdateRepo || repo.Fork || repo.Mirror || repo.Empty || repo.DefaultBranch != UpdateBranch {
		return UpdateSource{}, errors.New("固定リポジトリの出所を確認できません")
	}
	var branch struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := updateGet(ctx, client, base, token, "/repos/"+UpdateRepo+"/branches/"+UpdateBranch, &branch); err != nil {
		return UpdateSource{}, err
	}
	if branch.Name != UpdateBranch || !gitwork.ValidSHA(branch.Commit.ID) {
		return UpdateSource{}, errors.New("trunk のコミットを確認できません")
	}
	if req.SHA != "" && req.SHA != branch.Commit.ID {
		return UpdateSource{}, errors.New("指定の SHA は照合済みの trunk と一致しません")
	}
	return UpdateSource{Repo: UpdateRepo, Branch: UpdateBranch, SHA: branch.Commit.ID}, nil
}

// secureUpdateBase accepts only an https origin: plain HTTP cannot prove who answered.
func secureUpdateBase(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("真正性を確認できる https の Gitea URL だけを更新元にできます")
	}
	return "https://" + u.Host, nil
}

// updateHTTPClient forces certificate verification at the handshake, so the
// read token is never sent to a peer whose chain was not verified. A custom
// client keeps its trust roots but loses any verification bypass; a transport
// that cannot be constrained is replaced by one that fails every request.
func updateHTTPClient(custom *http.Client) *http.Client {
	client := http.Client{Timeout: 30 * time.Second}
	if custom != nil {
		client = *custom
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	switch rt := client.Transport.(type) {
	case nil:
		client.Transport = verifiedTransport(nil)
	case *http.Transport:
		client.Transport = verifiedTransport(rt)
	default:
		client.Transport = refusingTransport{}
	}
	return &client
}

func verifiedTransport(base *http.Transport) *http.Transport {
	// Build a fresh transport instead of cloning so that custom TLS dialers
	// (which could skip verification) are never carried over.
	t := &http.Transport{ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second}
	cfg := &tls.Config{}
	if base != nil {
		t.Proxy = base.Proxy
		t.DialContext = base.DialContext
		t.TLSHandshakeTimeout = base.TLSHandshakeTimeout
		if base.TLSClientConfig != nil {
			cfg = base.TLSClientConfig.Clone()
		}
	} else {
		t.Proxy = http.ProxyFromEnvironment
	}
	cfg.InsecureSkipVerify = false
	// An empty ServerName makes the handshake verify the certificate against
	// the host of the update URL, never against a caller-chosen name.
	cfg.ServerName = ""
	cfg.VerifyPeerCertificate = nil
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.VerifiedChains) == 0 {
			return errors.New("TLS 証明書を確認できません")
		}
		return nil
	}
	t.TLSClientConfig = cfg
	return t
}

type refusingTransport struct{}

func (refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("証明書検証を強制できない接続は使えません")
}

// updateGet reads one API resource. The answer must arrive over a TLS
// connection whose certificate chain was verified.
func updateGet(ctx context.Context, client *http.Client, base, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1"+path, nil)
	if err != nil {
		return errors.New("更新元への要求を作れません")
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("更新元の Gitea へ接続できません")
	}
	defer res.Body.Close()
	if res.TLS == nil || len(res.TLS.VerifiedChains) == 0 {
		return errors.New("更新元の TLS 証明書を確認できません")
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("更新元の読取が拒否されました（HTTP %d）", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, updateSourceResponseLimit+1))
	if err != nil || len(raw) > updateSourceResponseLimit {
		return errors.New("更新元の応答を読めません")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("更新元の応答が不正です")
	}
	return nil
}
