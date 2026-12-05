package apple

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const trunkSHA = "0123456789abcdef0123456789abcdef01234567"

type fakeGitea struct {
	*httptest.Server
	requests atomic.Int32
	repo     string
	branch   string
	status   int
}

func newFakeGitea(t *testing.T, tlsServer bool) *fakeGitea {
	t.Helper()
	f := &fakeGitea{
		repo:   fmt.Sprintf(`{"full_name":%q,"default_branch":"trunk"}`, UpdateRepo),
		branch: fmt.Sprintf(`{"name":"trunk","commit":{"id":%q}}`, trunkSHA),
		status: http.StatusOK,
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if r.Header.Get("Authorization") != "token readtoken" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.status != http.StatusOK {
			w.WriteHeader(f.status)
			return
		}
		switch r.URL.Path {
		case "/api/v1/repos/" + UpdateRepo:
			fmt.Fprint(w, f.repo)
		case "/api/v1/repos/" + UpdateRepo + "/branches/trunk":
			fmt.Fprint(w, f.branch)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if tlsServer {
		f.Server = httptest.NewTLSServer(handler)
	} else {
		f.Server = httptest.NewServer(handler)
	}
	t.Cleanup(f.Close)
	return f
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func updateTokenFile(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("readtoken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestAppleUpdateSource(t *testing.T) {
	ctx := context.Background()
	token := updateTokenFile(t)

	type tc struct {
		name    string
		prepare func(f *fakeGitea)
		req     UpdateRequest
		wantErr string
	}
	cases := []tc{
		{name: "照合済みtrunkのSHAを渡す"},
		{name: "固定リポジトリ・trunk・同じSHAの指定を受理する", req: UpdateRequest{Repo: UpdateRepo, Ref: "trunk", SHA: trunkSHA}},
		{name: "出所が別リポジトリなら拒否", prepare: func(f *fakeGitea) {
			f.repo = `{"full_name":"evil/issue-desk-worker","default_branch":"trunk"}`
		}, wantErr: "出所"},
		{name: "forkは出所未確認として拒否", prepare: func(f *fakeGitea) {
			f.repo = fmt.Sprintf(`{"full_name":%q,"default_branch":"trunk","fork":true}`, UpdateRepo)
		}, wantErr: "出所"},
		{name: "既定ブランチがtrunkでなければ拒否", prepare: func(f *fakeGitea) {
			f.repo = fmt.Sprintf(`{"full_name":%q,"default_branch":"main"}`, UpdateRepo)
		}, wantErr: "出所"},
		{name: "trunkのコミットが不正なら拒否", prepare: func(f *fakeGitea) {
			f.branch = `{"name":"trunk","commit":{"id":"abc"}}`
		}, wantErr: "trunk"},
		{name: "別名のブランチを返されたら拒否", prepare: func(f *fakeGitea) {
			f.branch = fmt.Sprintf(`{"name":"feature","commit":{"id":%q}}`, trunkSHA)
		}, wantErr: "trunk"},
		{name: "読取拒否", prepare: func(f *fakeGitea) { f.status = http.StatusForbidden }, wantErr: "拒否"},
		{name: "リダイレクトは辿らず拒否", prepare: func(f *fakeGitea) { f.status = http.StatusFound }, wantErr: "拒否"},
		{name: "未マージ参照", req: UpdateRequest{Ref: "codex/issue-1"}, wantErr: "trunk"},
		{name: "refs形式の参照", req: UpdateRequest{Ref: "refs/heads/trunk"}, wantErr: "trunk"},
		{name: "任意のSHA", req: UpdateRequest{SHA: strings.Repeat("a", 40)}, wantErr: "一致しません"},
		{name: "SHAの形式不正", req: UpdateRequest{SHA: "trunk"}, wantErr: "形式"},
		{name: "別リポジトリの指定", req: UpdateRequest{Repo: "other/repo"}, wantErr: "固定リポジトリ"},
		{name: "任意URL", req: UpdateRequest{URL: "https://example.com/x.git"}, wantErr: "指定できません"},
		{name: "持込アーカイブ", req: UpdateRequest{Archive: "/tmp/update.tar.gz"}, wantErr: "指定できません"},
		{name: "任意コマンド", req: UpdateRequest{Command: "sh -c id"}, wantErr: "指定できません"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeGitea(t, true)
			if c.prepare != nil {
				c.prepare(f)
			}
			cfg := UpdateSourceConfig{BaseURL: f.URL, TokenFile: token, HTTP: f.Client()}
			var handed []UpdateSource
			err := HandOffUpdateSource(ctx, cfg, c.req, func(s UpdateSource) error {
				handed = append(handed, s)
				return nil
			})
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("受理されるはずが拒否された: %v", err)
				}
				want := UpdateSource{Repo: UpdateRepo, Branch: UpdateBranch, SHA: trunkSHA}
				if len(handed) != 1 || handed[0] != want {
					t.Fatalf("後続へ渡した値 = %+v, 期待 %+v 1回", handed, want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("エラー = %v, 期待 %q を含む", err, c.wantErr)
			}
			if len(handed) != 0 {
				t.Fatalf("拒否したのに後続へ %d 回渡した", len(handed))
			}
		})
	}

	t.Run("入力の拒否では問い合わせも0回", func(t *testing.T) {
		f := newFakeGitea(t, true)
		cfg := UpdateSourceConfig{BaseURL: f.URL, TokenFile: token, HTTP: f.Client()}
		for _, req := range []UpdateRequest{{URL: "https://x"}, {Archive: "a"}, {Command: "c"}, {Ref: "other"}, {Repo: "o/r"}, {SHA: "zz"}} {
			if _, err := ResolveUpdateSource(ctx, cfg, req); err == nil {
				t.Fatalf("%+v を受理した", req)
			}
		}
		if n := f.requests.Load(); n != 0 {
			t.Fatalf("入力拒否で Gitea へ %d 回問い合わせた", n)
		}
	})

	t.Run("平文HTTPは接続せず拒否し後続へ渡さない", func(t *testing.T) {
		f := newFakeGitea(t, false)
		var handed int
		err := HandOffUpdateSource(ctx, UpdateSourceConfig{BaseURL: f.URL, TokenFile: token, HTTP: f.Client()}, UpdateRequest{}, func(UpdateSource) error {
			handed++
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("エラー = %v", err)
		}
		if handed != 0 || f.requests.Load() != 0 {
			t.Fatalf("渡した回数 %d、問い合わせ %d 回（どちらも0回のはず）", handed, f.requests.Load())
		}
	})

	t.Run("不正な接続先を拒否", func(t *testing.T) {
		for _, base := range []string{"", "ftp://gitea.example", "https://user:pw@gitea.example", "https://gitea.example/sub", "https://gitea.example?x=1", "https:///"} {
			if _, err := ResolveUpdateSource(ctx, UpdateSourceConfig{BaseURL: base, TokenFile: token}, UpdateRequest{}); err == nil {
				t.Fatalf("%q を受理した", base)
			}
		}
	})

	t.Run("証明書を検証できない応答は拒否", func(t *testing.T) {
		f := newFakeGitea(t, true)
		insecure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		var handed int
		err := HandOffUpdateSource(ctx, UpdateSourceConfig{BaseURL: f.URL, TokenFile: token, HTTP: insecure}, UpdateRequest{}, func(UpdateSource) error {
			handed++
			return nil
		})
		if err == nil {
			t.Fatal("検証無効のクライアントを受理した")
		}
		if handed != 0 || f.requests.Load() != 0 {
			t.Fatalf("渡した回数 %d、サーバーが受けた要求 %d（トークンも送られないはず）", handed, f.requests.Load())
		}
	})

	t.Run("更新元と異なるホスト名の証明書にはServerNameを指定しても送信しない", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "other.example"},
			DNSNames:              []string{"other.example"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		var hits atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		pool := x509.NewCertPool()
		pool.AddCert(leaf)
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "other.example"}}}
		var handed int
		err = HandOffUpdateSource(ctx, UpdateSourceConfig{BaseURL: srv.URL, TokenFile: token, HTTP: client}, UpdateRequest{}, func(UpdateSource) error {
			handed++
			return nil
		})
		if err == nil {
			t.Fatal("別ホスト名の証明書を受理した")
		}
		if handed != 0 || hits.Load() != 0 {
			t.Fatalf("渡した回数 %d、サーバーが受けた要求 %d（どちらも0回のはず）", handed, hits.Load())
		}
	})

	t.Run("検証を強制できない通信路は要求を送らず拒否", func(t *testing.T) {
		f := newFakeGitea(t, true)
		custom := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return f.Client().Transport.RoundTrip(r)
		})}
		if _, err := ResolveUpdateSource(ctx, UpdateSourceConfig{BaseURL: f.URL, TokenFile: token, HTTP: custom}, UpdateRequest{}); err == nil {
			t.Fatal("受理した")
		}
		if f.requests.Load() != 0 {
			t.Fatal("要求を送った")
		}
	})

	t.Run("読取トークンが不正なら問い合わせない", func(t *testing.T) {
		f := newFakeGitea(t, true)
		missing := filepath.Join(t.TempDir(), "none")
		if _, err := ResolveUpdateSource(ctx, UpdateSourceConfig{BaseURL: f.URL, TokenFile: missing, HTTP: f.Client()}, UpdateRequest{}); err == nil {
			t.Fatal("トークンが無いのに受理した")
		}
		if f.requests.Load() != 0 {
			t.Fatal("トークンが無いのに問い合わせた")
		}
	})

	t.Run("後続の失敗はそのまま返す", func(t *testing.T) {
		f := newFakeGitea(t, true)
		want := fmt.Errorf("次工程の失敗")
		err := HandOffUpdateSource(ctx, UpdateSourceConfig{BaseURL: f.URL, TokenFile: token, HTTP: f.Client()}, UpdateRequest{}, func(UpdateSource) error { return want })
		if err != want {
			t.Fatalf("エラー = %v", err)
		}
	})
}
