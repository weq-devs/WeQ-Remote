package webgateway

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"regexp"
	"time"
)

const accountEntryPath = "/_weq/connect"
const accountResumePath = "/_weq/accounts"
const cachedWorkspaceHeader = "X-WeQ-Cached-Workspace"
const workspaceRedirectLifetime = 15 * time.Second

// 与电脑的轻量入口使用同一来源和存储字段，兼容已有配对与缓存。
const accountEntryScript = `
(function () {
  var last;
  try {
    last = localStorage.getItem('weq.remote-last-account.v1');
    if (!last) {
      var workspace = JSON.parse(localStorage.getItem('weq.remote-web-startup.v1') || 'null');
      if (workspace && typeof workspace.uin === 'string' && /^\d+$/.test(workspace.uin) &&
          typeof workspace.configId === 'string' && workspace.configId.length > 0 && workspace.configId.length <= 512 &&
          typeof workspace.static === 'boolean' && typeof workspace.mobile === 'boolean') last = workspace.configId;
    }
  } catch (_) {}
  var query = new URLSearchParams({ resume: '1' });
  if (last) query.set('last', last);
  window.weqRemoteStartup = { state: 'loading', message: '正在确认账号' };
  window.dispatchEvent(new Event('weq-remote-startup'));
  location.replace('/_weq/accounts?' + query);
})();`

var accountEntryPolicy = func() string {
	digest := sha256.Sum256([]byte(accountEntryScript))
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'; frame-ancestors 'none'"
}()

var workspaceDocumentPath = regexp.MustCompile(`^/_weq/account/[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}/[a-f0-9-]{36}/$`)

type workspaceDocument struct {
	path, release string
	expiresAt     time.Time
}

func serveAccountEntry(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", accountEntryPolicy)
	_, _ = io.WriteString(w, "<!doctype html><meta charset=\"utf-8\"><title>WeQ</title><script>"+accountEntryScript+"</script>")
}

func (g *Gateway) offerWorkspaceDocument(r *http.Request, routeDone chan struct{}) {
	r.Header.Del(cachedWorkspaceHeader)
	if r.Method != http.MethodGet || r.URL.Path != accountResumePath {
		return
	}
	query := r.URL.Query()
	if query.Get("resume") != "1" || query.Get("last") == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if release := g.activeRelease.Load().(string); g.routeDone == routeDone && release != "" && release == g.upstreamRelease {
		r.Header.Set(cachedWorkspaceHeader, release)
	}
}

func (g *Gateway) confirmWorkspaceDocument(resp *http.Response, routeDone chan struct{}) {
	release := resp.Header.Get(cachedWorkspaceHeader)
	resp.Header.Del(cachedWorkspaceHeader)
	if resp.StatusCode != http.StatusSeeOther || !Credential(release) ||
		resp.Request == nil || resp.Request.Header.Get(cachedWorkspaceHeader) != release {
		return
	}
	path := resp.Header.Get("Location")
	if !workspaceDocumentPath.MatchString(path) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.routeDone == routeDone && release == g.upstreamRelease && release == g.activeRelease.Load().(string) {
		g.workspaceDocument = workspaceDocument{path: path, release: release, expiresAt: time.Now().Add(workspaceRedirectLifetime)}
	}
}

func (g *Gateway) takeWorkspaceDocument(r *http.Request, release string) bool {
	if r.Method != http.MethodGet || r.URL.RawQuery != "" || !workspaceDocumentPath.MatchString(r.URL.Path) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	doc := g.workspaceDocument
	if doc.path != r.URL.Path {
		return false
	}
	g.workspaceDocument = workspaceDocument{}
	return doc.release == release && release == g.upstreamRelease &&
		release == g.activeRelease.Load().(string) && time.Now().Before(doc.expiresAt)
}
