package androidnet

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type remoteRoutes struct {
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	endpoints []string
	entry     string
	pin       string
	open      func(context.Context, string) (*Client, error)
	active    *Client
	endpoint  string
	clients   map[string]*Client
	embedded  *Client
	closed    bool
	// 已配对设备恢复连接时，选路探测直接读取鉴权状态，结果留给首次状态请求复用。
	probeToken string
	probeRaw   string
}

// NewMultiClient 先探测路径再提交一次配对；原始 Key 不进入保存的连接资料。
// 传入已配对令牌时探测改为鉴权状态读取，避免连接时再重复核验一次。
func NewMultiClient(stateDir, rawEndpoints, fingerprint, authKey, token string) (*Client, error) {
	client, err := NewPendingMultiClient(stateDir, rawEndpoints, fingerprint, authKey, token)
	if err != nil {
		return nil, err
	}
	if err := client.ConnectRoutes(); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

// NewPendingMultiClient 先创建可关闭的连接句柄，让界面能取消正在进行的探测或入网。
func NewPendingMultiClient(stateDir, rawEndpoints, fingerprint, authKey, token string) (*Client, error) {
	var endpoints []string
	if err := json.Unmarshal([]byte(rawEndpoints), &endpoints); len(rawEndpoints) > 4096 || err != nil || !validRoutes(endpoints, fingerprint) {
		return nil, errors.New("invalid connection routes")
	}
	routes := &remoteRoutes{endpoints: endpoints, pin: fingerprint, clients: make(map[string]*Client), probeToken: token}
	openEmbedded := func(ctx context.Context) (*Client, error) {
		var err error
		if routes.embedded == nil {
			if authKey != "" {
				routes.embedded, err = NewEnrolledClient(stateDir, authKey)
			} else {
				routes.embedded, err = NewClient(stateDir)
			}
		}
		if err != nil {
			return nil, err
		}
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			raw, err := routes.embedded.statusContext(ctx)
			var status struct {
				State    string `json:"state"`
				LoginURL string `json:"loginURL"`
			}
			if err == nil && json.Unmarshal([]byte(raw), &status) == nil {
				if status.State == "Running" {
					return routes.embedded, nil
				}
				if status.LoginURL != "" || status.State == "NeedsMachineAuth" {
					break
				}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		return nil, errors.New("Tailscale 入网未完成，请重新生成包含 Key 的配对码")
	}
	if authKey != "" {
		if !authKeyPattern.MatchString(authKey) {
			return nil, errors.New("invalid enrollment key")
		}
		hasEmbedded := false
		for _, endpoint := range endpoints {
			if validEndpoint(endpoint) {
				hasEmbedded = true
			}
		}
		if !hasEmbedded {
			return nil, errors.New("missing embedded connection route")
		}
	}
	routes.ctx, routes.cancel = context.WithCancel(context.Background())
	routes.open = func(ctx context.Context, endpoint string) (*Client, error) {
		if strings.HasPrefix(endpoint, "https:") {
			return NewDirectClient(endpoint, routes.pin)
		}
		return openEmbedded(ctx)
	}
	return &Client{routes: routes}, nil
}

func (c *Client) ConnectRoutes() error {
	if c.routes == nil {
		return errors.New("not a multi-route connection")
	}
	c.routes.mu.Lock()
	defer c.routes.mu.Unlock()
	return c.routes.selectRoute()
}

func validRoutes(endpoints []string, fingerprint string) bool {
	if len(endpoints) == 0 || len(endpoints) > 8 || !hexCredential(fingerprint) {
		return false
	}
	seen := make(map[string]bool)
	for _, endpoint := range endpoints {
		if seen[endpoint] || !(validEndpoint(endpoint) || validDirectEndpoint(endpoint)) {
			return false
		}
		seen[endpoint] = true
	}
	return true
}

type routeCatalog struct {
	Endpoints []string `json:"endpoints"`
	Pin       string   `json:"fingerprint"`
}

func updatedRoutes(raw, active, knownPin string, allowsEmbedded bool) (routeCatalog, bool) {
	var catalog routeCatalog
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &catalog) != nil || catalog.Endpoints == nil ||
		!hexCredential(catalog.Pin) || (knownPin != "" && catalog.Pin != knownPin) ||
		(len(catalog.Endpoints) > 0 && !validRoutes(catalog.Endpoints, catalog.Pin)) ||
		!(validDirectEndpoint(active) || validEndpoint(active)) {
		return routeCatalog{}, false
	}
	routes := catalog.Endpoints[:0]
	activeListed := false
	for _, endpoint := range catalog.Endpoints {
		if allowsEmbedded || !validEndpoint(endpoint) {
			routes = append(routes, endpoint)
			activeListed = activeListed || active == endpoint
		}
	}
	if !activeListed {
		if len(routes) == 8 {
			routes = routes[:7]
		}
		routes = append(routes, active)
	}
	catalog.Endpoints = routes
	return catalog, true
}

// RefreshRoutes 应用已通过鉴权的状态响应。调用方的原始入口保持有效，供网页网关与状态请求使用。
func (c *Client) RefreshRoutes(endpoint, token, pin, raw string, allowsEmbedded bool) string {
	if r := c.routes; r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed || endpoint != r.entry || r.active == nil {
			return ""
		}
		endpoint, pin = r.endpoint, r.pin
		if hexCredential(token) {
			r.probeToken = token
		}
	}
	catalog, ok := updatedRoutes(raw, endpoint, pin, allowsEmbedded)
	if !ok {
		return ""
	}
	if r := c.routes; r != nil {
		r.endpoints, r.pin = catalog.Endpoints, catalog.Pin
		for address, client := range r.clients {
			if !slices.Contains(r.endpoints, address) {
				delete(r.clients, address)
				if client != r.embedded && client != r.active {
					client.Close()
				}
			}
		}
	}
	data, _ := json.Marshal(catalog)
	return string(data)
}

func (r *remoteRoutes) selectRoute() error {
	parent := r.ctx
	if parent == nil {
		parent = context.Background()
	}
	return r.selectRouteContext(parent)
}

func (r *remoteRoutes) selectRouteContext(parent context.Context) error {
	if r.closed {
		return errors.New("connection closed")
	}
	if r.entry == "" {
		r.entry = r.endpoints[0]
	}
	type candidate struct {
		endpoint string
		client   *Client
		delay    time.Duration
	}
	type outcome struct {
		candidate
		err      error
		fatal    bool
		probeRaw string
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var workers [][]candidate
	var embedded []candidate
	var lanDelay, systemDelay time.Duration
	for _, endpoint := range r.endpoints {
		entry := candidate{endpoint: endpoint, client: r.clients[endpoint]}
		if strings.HasPrefix(endpoint, "http:") {
			embedded = append(embedded, entry)
		} else {
			address, _ := url.Parse(endpoint)
			if strings.HasPrefix(address.Hostname(), "100.") {
				entry.delay, systemDelay = systemDelay, systemDelay+150*time.Millisecond
			} else {
				entry.delay, lanDelay = lanDelay, lanDelay+150*time.Millisecond
			}
			workers = append(workers, []candidate{entry})
		}
	}
	if len(embedded) > 0 {
		workers = append(workers, embedded)
	}
	results := make(chan outcome, len(r.endpoints))
	var pending sync.WaitGroup
	// 各种连接方式同时启动；同类 HTTPS 备用地址错峰，内嵌路径共用一个 worker。
	for _, worker := range workers {
		pending.Add(1)
		go func(entries []candidate) {
			defer pending.Done()
			if delay := entries[0].delay; delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			for _, entry := range entries {
				if ctx.Err() != nil {
					return
				}
				var err error
				if entry.client == nil {
					entry.client, err = r.open(ctx, entry.endpoint)
					if err != nil {
						results <- outcome{candidate: entry, err: err}
						continue
					}
				}
				// 已配对设备用鉴权状态探测；未批准的设备只能读 hello。
				path, token := "/v1/hello", ""
				if r.probeToken != "" {
					path, token = "/v1/status", r.probeToken
				}
				raw, err := entry.client.requestContext(ctx, entry.endpoint, path, "GET", token, "")
				if err != nil {
					var failure *remoteTransportError
					fatal := !errors.Is(err, errPinnedCertificate) && !(errors.As(err, &failure) && failure.retry)
					results <- outcome{candidate: entry, err: err, fatal: fatal}
					if fatal {
						return
					}
					continue
				}
				var response struct {
					Status int
					Body   string
				}
				var reply struct {
					Product  string
					Protocol int
					Scope    string
					Online   bool
				}
				if json.Unmarshal([]byte(raw), &response) != nil {
					results <- outcome{candidate: entry, err: errors.New("电脑返回了不兼容的数据"), fatal: true}
					return
				}
				if response.Status == 401 {
					results <- outcome{candidate: entry, err: errors.New("设备未授权或授权已被撤销，请重新配对"), fatal: true}
					return
				}
				if response.Status != 200 || json.Unmarshal([]byte(response.Body), &reply) != nil || reply.Product != "WeQ Remote" || reply.Protocol != 1 {
					results <- outcome{candidate: entry, err: errors.New("电脑返回了不兼容的数据"), fatal: true}
					return
				}
				probeRaw := ""
				if path == "/v1/status" {
					if reply.Scope != "status:read" || !reply.Online {
						results <- outcome{candidate: entry, err: errors.New("电脑返回了不兼容的数据"), fatal: true}
						return
					}
					// 选路成功的这次状态读取就是本次连接的核验，留给首次状态请求直接使用。
					probeRaw = raw
				}
				results <- outcome{candidate: entry, probeRaw: probeRaw}
				return
			}
		}(worker)
	}
	go func() { pending.Wait(); close(results) }()
	var winner *candidate
	failure := errors.New("无法连接电脑，请检查局域网或 Tailscale 连接")
	decided := false
	for result := range results {
		if result.client != nil {
			r.clients[result.endpoint] = result.client
		}
		if decided {
			continue
		}
		if result.err == nil {
			selected := result.candidate
			winner = &selected
			r.probeRaw = result.probeRaw
			decided = true
			cancel()
		} else if result.fatal {
			failure = result.err
			decided = true
			cancel()
		} else if errors.Is(result.err, errPinnedCertificate) {
			failure = result.err
		}
	}
	if winner == nil {
		return failure
	}
	if r.active != nil && r.active != winner.client {
		r.active.CloseWeb()
	}
	r.active, r.endpoint = winner.client, winner.endpoint
	return nil
}

func (r *remoteRoutes) checkConnection(ctx context.Context, endpoint, token string, recoverRoutes bool) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || endpoint != r.entry || r.active == nil {
		return "", errors.New("invalid connection")
	}
	if recoverRoutes {
		if err := r.selectRouteContext(ctx); err != nil {
			return "", err
		}
	}
	if cached, ok := r.takeProbe("/v1/status", "GET"); ok {
		return cached, nil
	}
	return r.active.requestContext(ctx, r.endpoint, "/v1/status", "GET", token, "")
}

func (r *remoteRoutes) request(endpoint, path, method, token, body string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || endpoint != r.entry || r.active == nil {
		return "", errors.New("invalid connection")
	}
	if cached, ok := r.takeProbe(path, method); ok {
		return cached, nil
	}
	parent := r.ctx
	if parent == nil {
		parent = context.Background()
	}
	result, err := r.active.requestContext(parent, r.endpoint, path, method, token, body)
	// POST 可能已到达电脑，不能在另一条路径重发消费一次性邀请。
	var failure *remoteTransportError
	if err != nil && method == "GET" && (errors.Is(err, errPinnedCertificate) || (errors.As(err, &failure) && failure.retry)) {
		if err = r.selectRoute(); err == nil {
			if cached, ok := r.takeProbe(path, method); ok {
				return cached, nil
			}
			return r.active.requestContext(parent, r.endpoint, path, method, token, body)
		}
	}
	return result, err
}

// takeProbe 只把选路时已取得的鉴权状态交给紧随其后的首次状态读取；其他请求立即作废这份缓存。
func (r *remoteRoutes) takeProbe(path, method string) (string, bool) {
	if r.probeRaw == "" {
		return "", false
	}
	cached := r.probeRaw
	r.probeRaw = ""
	if method == "GET" && path == "/v1/status" {
		return cached, true
	}
	return "", false
}

func (r *remoteRoutes) openWeb(endpoint, token, secret string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || endpoint != r.entry || r.active == nil {
		return "", errors.New("invalid connection")
	}
	return r.active.OpenWeb(r.endpoint, token, secret)
}

func (r *remoteRoutes) closeWeb() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, client := range r.clients {
		client.CloseWeb()
	}
}

func (r *remoteRoutes) status() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.active == nil {
		return "", errors.New("connection closed")
	}
	return `{"state":"Running","loginURL":""}`, nil
}

func (r *remoteRoutes) close() {
	if r.cancel != nil {
		r.cancel()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, client := range r.clients {
		if client != r.embedded {
			client.Close()
		}
	}
	if r.embedded != nil {
		r.embedded.Close()
	}
	r.clients = nil
	r.active = nil
}
