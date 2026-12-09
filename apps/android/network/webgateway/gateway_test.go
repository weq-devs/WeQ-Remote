package webgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGatewayRecoversClosedListenerOnSameOrigin(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	token := strings.Repeat("a", 64)
	secret := strings.Repeat("b", 64)
	gateway, err := Open(token, secret)
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	gateway.Attach(target, http.DefaultTransport)

	fetch := func() (int, string, error) {
		client := &http.Client{
			Timeout:   2 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		}
		req, reqErr := http.NewRequest(http.MethodGet, gateway.Origin()+"/trpc/health", nil)
		if reqErr != nil {
			return 0, "", reqErr
		}
		req.Header.Set("Cookie", "weq_remote_local="+secret)
		res, doErr := client.Do(req)
		if doErr != nil {
			return 0, "", doErr
		}
		defer res.Body.Close()
		body, readErr := io.ReadAll(res.Body)
		return res.StatusCode, string(body), readErr
	}

	status, body, err := fetch()
	if err != nil || status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("initial request failed: status=%d body=%q err=%v", status, body, err)
	}

	// 模拟 iOS 后台挂起回收本地监听套接字。
	gateway.mu.Lock()
	stale := gateway.listener
	gateway.mu.Unlock()
	if stale == nil {
		t.Fatal("expected active listener")
	}
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}

	if !gateway.EnsureListening() {
		t.Fatal("expected gateway listener to recover on the same origin")
	}
	status, body, err = fetch()
	if err != nil || status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("recovered request failed: status=%d body=%q err=%v", status, body, err)
	}

	gateway.Close()
	if gateway.EnsureListening() {
		t.Fatal("closed gateway should not report listening")
	}
}
