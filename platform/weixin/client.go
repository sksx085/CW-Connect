package weixin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	defaultBaseURL    = "https://ilinkai.weixin.qq.com"
	defaultCDNBaseURL = "https://novac2c.cdn.weixin.qq.com/c2c"

	defaultLongPollTimeout = 35 * time.Second
	defaultAPITimeout      = 15 * time.Second
	defaultSendInterval    = 2 * time.Second

	// maxIlinkHTTPResponseBody caps JSON response size (getUpdates may batch many msgs).
	maxIlinkHTTPResponseBody = 64 << 20

	channelVersion = "cc-connect-weixin/1.0"
)

type apiClient struct {
	baseURL    string
	token      string
	routeTag   string
	httpClient *http.Client

	sendMu          sync.Mutex
	sendCooldown    atomic.Pointer[sendCooldown]
	sendBackoffPath string
	sendBackoff     time.Duration
	minSendInterval time.Duration
	lastSendAt      time.Time
}

type sendCooldown struct {
	Until            time.Time `json:"until"`
	WaitForMessageAt time.Time `json:"wait_for_message_after,omitzero"`
	Peer             string    `json:"peer,omitempty"`
	RejectedToken    string    `json:"rejected_token_sha256,omitempty"`
}

func isLoopbackBaseURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newAPIClient(baseURL, token, routeTag string, httpClient *http.Client) *apiClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/") + "/"
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultAPITimeout}
	}
	minInterval := defaultSendInterval
	if isLoopbackBaseURL(baseURL) {
		minInterval = 0
	}
	return &apiClient{
		baseURL:         baseURL,
		token:           strings.TrimSpace(token),
		routeTag:        strings.TrimSpace(routeTag),
		httpClient:      httpClient,
		sendBackoff:     time.Duration(defaultBurstWindowSecs) * time.Second,
		minSendInterval: minInterval,
	}
}

func (c *apiClient) loadSendBackoff(path string, window time.Duration) {
	c.sendBackoffPath = path
	if window > 0 {
		c.sendBackoff = window
	}
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err == nil {
		var state sendCooldown
		if err = json.Unmarshal(data, &state); err != nil {
			// Older releases stored just the deadline.
			state.Until, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
		}
		if err == nil {
			c.sendCooldown.Store(&state)
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("weixin: read outbound cooldown", "error", err)
	}
}

func (c *apiClient) outboundBackoffUntil() time.Time {
	if state := c.sendCooldown.Load(); state != nil {
		return state.Until
	}
	return time.Time{}
}

func (c *apiClient) checkSendBackoff() error {
	return c.checkSendRoute("", "", time.Time{})
}

func (s *sendCooldown) canTryNewReply(peer, token string, receivedAt time.Time) bool {
	return s != nil && !s.WaitForMessageAt.IsZero() && receivedAt.After(s.WaitForMessageAt) &&
		peer == s.Peer && token != "" && tokenDigest(token) != s.RejectedToken
}

func (c *apiClient) checkSendRoute(peer, token string, receivedAt time.Time) error {
	state := c.sendCooldown.Load()
	if state == nil || state.canTryNewReply(peer, token, receivedAt) {
		return nil
	}
	if !state.WaitForMessageAt.IsZero() ||
		(peer != "" && peer == state.Peer && state.RejectedToken == tokenDigest(token)) {
		return fmt.Errorf("weixin: waiting for a new reply context after ilink ret=-2")
	}
	if time.Now().Before(state.Until) {
		return fmt.Errorf("weixin: outbound delivery cooling down after ilink ret=-2 until %s", state.Until.Format(time.RFC3339))
	}
	return nil
}

func tokenDigest(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
}

func (c *apiClient) beginSendBackoff(peer, token string, waitForMessage bool) {
	now := time.Now()
	state := sendCooldown{Until: now.Add(c.sendBackoff)}
	if previous := c.sendCooldown.Load(); previous != nil {
		state.Peer, state.RejectedToken = previous.Peer, previous.RejectedToken
	}
	if waitForMessage && peer != "" && token != "" {
		state.WaitForMessageAt = now
		state.Peer, state.RejectedToken = peer, tokenDigest(token)
	}
	c.saveSendCooldown(state)
}

func (c *apiClient) saveSendCooldown(state sendCooldown) {
	c.sendCooldown.Store(&state)
	if c.sendBackoffPath == "" {
		return
	}
	data, err := json.Marshal(state)
	if err == nil {
		err = core.AtomicWriteFile(c.sendBackoffPath, data, 0o600)
	}
	if err != nil {
		slog.Warn("weixin: persist outbound cooldown", "error", err)
	}
}

func (c *apiClient) longPollClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultLongPollTimeout
	}
	tr := http.DefaultTransport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := t.Clone()
		tr = cloned
	}
	return &http.Client{
		Timeout:   timeout + 5*time.Second,
		Transport: tr,
	}
}

func randomWechatUIN() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return base64.StdEncoding.EncodeToString([]byte("0000"))
	}
	u := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%d", u)))
}

func (c *apiClient) post(ctx context.Context, endpoint string, body []byte, timeout time.Duration, label string) ([]byte, error) {
	url := c.baseURL + strings.TrimPrefix(endpoint, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("weixin: %s: new request: %w", label, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AuthorizationType", "ilink_bot_token")
	req.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))
	req.Header.Set("X-WECHAT-UIN", randomWechatUIN())
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.routeTag != "" {
		req.Header.Set("SKRouteTag", c.routeTag)
	}

	client := c.httpClient
	if timeout > 0 {
		// Dedicated client so long-poll does not inherit short Timeout from default client.
		client = c.longPollClient(timeout)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("weixin: %s: %w", label, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxIlinkHTTPResponseBody+1))
	if err != nil {
		return nil, fmt.Errorf("weixin: %s: read body: %w", label, err)
	}
	if len(raw) > maxIlinkHTTPResponseBody {
		return nil, fmt.Errorf("weixin: %s: response body exceeds %d bytes", label, maxIlinkHTTPResponseBody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("weixin: %s: http %d: %s", label, resp.StatusCode, truncateForLog(raw, 512))
	}
	return raw, nil
}

func truncateForLog(b []byte, max int) string {
	s := string(b)
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func (c *apiClient) getUpdates(ctx context.Context, buf string, timeoutMs int) (*getUpdatesResp, error) {
	timeout := defaultLongPollTimeout
	if timeoutMs > 0 {
		timeout = time.Duration(timeoutMs) * time.Millisecond
	}
	req := getUpdatesReq{
		GetUpdatesBuf: buf,
		BaseInfo:      baseInfo{ChannelVersion: channelVersion},
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	raw, err := c.post(ctx, "ilink/bot/getupdates", payload, timeout, "getUpdates")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return &getUpdatesResp{Ret: 0, Msgs: nil, GetUpdatesBuf: buf}, nil
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return &getUpdatesResp{Ret: 0, Msgs: nil, GetUpdatesBuf: buf}, nil
		}
		return nil, err
	}
	var out getUpdatesResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("weixin: getUpdates json: %w", err)
	}
	return &out, nil
}

func (c *apiClient) sendMessage(ctx context.Context, msg *sendMessageReq, receivedAt time.Time) error {
	if msg == nil {
		return fmt.Errorf("weixin: sendMessage: nil request")
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	peer, token := msg.Msg.ToUserID, msg.Msg.ContextToken
	if err := c.checkSendRoute(peer, token, receivedAt); err != nil {
		return err
	}
	if c.minSendInterval > 0 && !c.lastSendAt.IsZero() {
		if wait := c.minSendInterval - time.Since(c.lastSendAt); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	msg.BaseInfo = baseInfo{ChannelVersion: channelVersion}
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	raw, err := c.post(ctx, "ilink/bot/sendmessage", payload, 0, "sendMessage")
	c.lastSendAt = time.Now()
	if err != nil {
		return err
	}
	var resp sendMessageResp
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("weixin: sendMessage: response json: %w: %s", err, truncateForLog(raw, 256))
		}
	}
	if resp.Ret != 0 {
		if resp.Ret == -2 {
			// A rejected deferred send can be retried with credentials from
			// a newer user message. A refusal on that direct reply still
			// starts the normal account-wide cooldown.
			deferredPrepareFailure := receivedAt.IsZero() && resp.Errcode == 0 && strings.EqualFold(strings.TrimSpace(resp.Errmsg), "prepare failed")
			c.beginSendBackoff(peer, token, deferredPrepareFailure)
		}
		slog.Warn("weixin: sendMessage declined by API",
			"ret", resp.Ret, "errcode", resp.Errcode, "errmsg", resp.Errmsg,
			"content_len", len(payload))
		return fmt.Errorf("weixin: sendMessage: ret=%d errcode=%d errmsg=%s",
			resp.Ret, resp.Errcode, resp.Errmsg)
	}
	if state := c.sendCooldown.Load(); state.canTryNewReply(peer, token, receivedAt) {
		c.saveSendCooldown(sendCooldown{Peer: state.Peer, RejectedToken: state.RejectedToken})
		slog.Info("weixin: outbound delivery restored on a new inbound context")
	}
	return nil
}

func (c *apiClient) getUploadURL(ctx context.Context, req getUploadURLRequest) (*getUploadURLResponse, error) {
	req.BaseInfo = baseInfo{ChannelVersion: channelVersion}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	raw, err := c.post(ctx, "ilink/bot/getuploadurl", payload, 0, "getUploadUrl")
	if err != nil {
		return nil, err
	}
	var out getUploadURLResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("weixin: getUploadUrl json: %w", err)
	}
	// 兼容微信 iLink API 变更：新版返回 upload_full_url 而非 upload_param
	// upload_full_url 是完整的 CDN 上传地址，可独立作为成功路径
	if strings.TrimSpace(out.UploadParam) == "" && strings.TrimSpace(out.UploadFullURL) == "" {
		return nil, fmt.Errorf("weixin: getUploadUrl: empty upload_param and upload_full_url in %s", truncateForLog(raw, 512))
	}
	return &out, nil
}

func (c *apiClient) getConfig(ctx context.Context, userID, contextToken string) (*getConfigResp, error) {
	req := getConfigReq{
		UserID:       userID,
		ContextToken: contextToken,
		BaseInfo:     baseInfo{ChannelVersion: channelVersion},
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	raw, err := c.post(ctx, "ilink/bot/getconfig", payload, 0, "getConfig")
	if err != nil {
		return nil, err
	}
	var out getConfigResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("weixin: getConfig json: %w", err)
	}
	if out.Ret != 0 || out.Errcode != 0 {
		return nil, fmt.Errorf("weixin: getConfig ret=%d errcode=%d errmsg=%s", out.Ret, out.Errcode, out.Errmsg)
	}
	return &out, nil
}

func (c *apiClient) sendTyping(ctx context.Context, userID, typingTicket string, status int) error {
	req := sendTypingReq{
		IlinkUserID:  userID,
		TypingTicket: typingTicket,
		Status:       status,
		BaseInfo:     baseInfo{ChannelVersion: channelVersion},
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = c.post(ctx, "ilink/bot/sendtyping", payload, 0, "sendTyping")
	return err
}

func (c *apiClient) sendText(ctx context.Context, to, text, contextToken, clientID string, receivedAt time.Time) error {
	if strings.TrimSpace(contextToken) == "" {
		return fmt.Errorf("weixin: context_token is required for send")
	}
	items := []messageItem{}
	if strings.TrimSpace(text) != "" {
		items = append(items, messageItem{
			Type:     messageItemText,
			TextItem: &textItem{Text: text},
		})
	}
	if len(items) == 0 {
		return fmt.Errorf("weixin: sendText: empty item_list")
	}
	msg := sendMessageReq{
		Msg: weixinOutboundMsg{
			FromUserID:   "",
			ToUserID:     to,
			ClientID:     clientID,
			MessageType:  messageTypeBot,
			MessageState: messageStateFinish,
			ItemList:     items,
			ContextToken: contextToken,
		},
	}
	return c.sendMessage(ctx, &msg, receivedAt)
}
