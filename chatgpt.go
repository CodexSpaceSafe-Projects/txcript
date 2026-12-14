package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	chatGPTOrigin        = "https://chatgpt.com"
	pageSize             = 100
	maxResponseBytes     = 128 << 20
	maxRequestAttempts   = 3
	maxRetryAfterSeconds = 30
)

var conversationID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
var errResponseTooLarge = errors.New("ChatGPT response exceeded 128 MiB")

type chatRequestPolicy interface {
	beforeRequest(context.Context) error
	rateLimited(context.Context, uint64) error
}

type chatRequestPolicyKey struct{}

type chatClient struct {
	http       *http.Client
	origin     string
	reloadAuth func() (credentials, error)
	wait       func(context.Context, time.Duration) error

	authMu       sync.Mutex
	auth         credentials
	archiveScope string
}

func newChatClient(auth credentials) *chatClient {
	transport := &http.Transport{
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     30 * time.Second,
	}
	return &chatClient{
		http: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		origin: chatGPTOrigin,
		auth:   auth,
		wait:   waitForChatRetry,
	}
}

func (c *chatClient) get(ctx context.Context, path string) (json.RawMessage, error) {
	policy, _ := ctx.Value(chatRequestPolicyKey{}).(chatRequestPolicy)
	reloaded := false
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if policy != nil {
			if err := policy.beforeRequest(ctx); err != nil {
				return nil, err
			}
		}
		c.authMu.Lock()
		auth := c.auth
		c.authMu.Unlock()
		body, err := c.getOnce(ctx, path, auth)
		if err == nil {
			return body, nil
		}
		if failure, ok := err.(*chatHTTPError); policy != nil && ok && failure.status == http.StatusTooManyRequests {
			if err := policy.rateLimited(ctx, failure.retryAfterSeconds); err != nil {
				return nil, err
			}
			return nil, failure
		}
		if attempt == maxRequestAttempts {
			return nil, fmt.Errorf("ChatGPT request failed after %d attempts: %w", attempt, err)
		}

		delay := (250 * time.Millisecond) << (attempt - 1)
		switch failure := err.(type) {
		case *chatHTTPError:
			if failure.status == http.StatusUnauthorized && !reloaded {
				reloaded = true
				if c.useRefreshedAuth(auth) {
					continue
				}
			}
			if !retryableHTTPStatus(failure.status) || failure.retryAfterSeconds > maxRetryAfterSeconds {
				return nil, err
			}
			delay = max(delay, time.Duration(failure.retryAfterSeconds)*time.Second)
			if failure.status == http.StatusTooManyRequests && failure.retryAfterSeconds == 0 {
				delay = (2 * time.Second) << (attempt - 1)
			}
		case transientChatError:
		default:
			return nil, err
		}

		if err := c.wait(ctx, delay); err != nil {
			return nil, err
		}
	}
}

func (c *chatClient) useRefreshedAuth(previous credentials) bool {
	if c.reloadAuth == nil {
		return false
	}
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.auth.accessToken != previous.accessToken {
		return c.matchesAuthScope(c.auth, previous)
	}
	fresh, err := c.reloadAuth()
	if err != nil || !c.matchesAuthScope(fresh, previous) ||
		fresh.accessToken == previous.accessToken || !validCredentialHeader(fresh.accessToken) {
		return false
	}
	c.auth = fresh
	return true
}

// matchesAuthScope reads the pinned scope under authMu.
func (c *chatClient) matchesAuthScope(candidate, previous credentials) bool {
	if candidate.accountID != previous.accountID {
		return false
	}
	if c.archiveScope == "" {
		return true
	}
	scope, err := candidate.archiveScope()
	return err == nil && scope == c.archiveScope
}

func (c *chatClient) pinArchiveScope() (string, error) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	scope, err := c.auth.archiveScope()
	if err != nil {
		return "", err
	}
	if c.archiveScope != "" && c.archiveScope != scope {
		return "", errors.New("Codex login changed account or workspace during archive sync")
	}
	c.archiveScope = scope
	return scope, nil
}

func (c *chatClient) getOnce(ctx context.Context, path string, auth credentials) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+path, nil)
	if err != nil {
		return nil, errors.New("could not construct ChatGPT request")
	}
	req.Header.Set("Authorization", "Bearer "+auth.accessToken)
	req.Header.Set("ChatGPT-Account-ID", auth.accountID)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "txcript")
	req.Header.Set("Originator", "txcript")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, chatRequestError(ctx, err, "could not connect to ChatGPT over HTTPS")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure := &chatHTTPError{status: resp.StatusCode}
		if retryableHTTPStatus(resp.StatusCode) {
			failure.retryAfterSeconds = retryAfterSeconds(resp.Header.Get("Retry-After"), time.Now())
		}
		return nil, failure
	}
	if resp.ContentLength > maxResponseBytes {
		return nil, errResponseTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, chatRequestError(ctx, err, "could not read the ChatGPT response")
	}
	if len(body) > maxResponseBytes {
		return nil, errResponseTooLarge
	}
	return body, nil
}

type chatHTTPError struct {
	status            int
	retryAfterSeconds uint64
}

func (e *chatHTTPError) Error() string {
	message := fmt.Sprintf("ChatGPT returned HTTP %d", e.status)
	switch e.status {
	case http.StatusUnauthorized:
		return message + ". Open Codex to refresh your ChatGPT login or run `codex login` and choose ChatGPT sign-in"
	case http.StatusForbidden:
		return message + ". The private history endpoint denied this request. Check ChatGPT access for your account and network, or use ChatGPT's data export"
	case http.StatusNotFound:
		return message + ". The conversation or private history endpoint is unavailable"
	case http.StatusGone:
		return message + ". The conversation or private history endpoint is no longer available"
	}
	if e.status >= 300 && e.status < 400 {
		return message + ". The private history endpoint redirected the request. Check ChatGPT access from your network, or use ChatGPT's data export"
	}
	if e.retryAfterSeconds != 0 {
		return fmt.Sprintf("%s. Wait at least %d seconds before trying again", message, e.retryAfterSeconds)
	}
	if e.status == http.StatusTooManyRequests {
		return message + ". Wait before trying again"
	}
	return message
}

func retryableHTTPStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryAfterSeconds(value string, now time.Time) uint64 {
	value = strings.TrimSpace(value)
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		return seconds
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return uint64(date.Unix() - now.Unix())
	}
	return 0
}

type transientChatError string

func (e transientChatError) Error() string { return string(e) }

func chatRequestError(ctx context.Context, cause error, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var certificateError *tls.CertificateVerificationError
	if errors.As(cause, &certificateError) {
		return errors.New("could not verify ChatGPT's TLS certificate. Check your network, system trust store, and system time")
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(cause, context.DeadlineExceeded) || (errors.As(cause, &timeout) && timeout.Timeout()) {
		return transientChatError("ChatGPT request timed out")
	}
	var dnsError *net.DNSError
	if errors.As(cause, &dnsError) {
		const dnsMessage = "could not resolve ChatGPT over DNS. Check your network and DNS configuration"
		if dnsError.IsTemporary {
			return transientChatError(dnsMessage)
		}
		return errors.New(dnsMessage)
	}
	if errors.Is(cause, io.EOF) || errors.Is(cause, io.ErrUnexpectedEOF) ||
		errors.Is(cause, syscall.ECONNRESET) || errors.Is(cause, syscall.ECONNABORTED) || errors.Is(cause, syscall.EPIPE) {
		return transientChatError(message)
	}
	return errors.New(message)
}

func waitForChatRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type conversationSummary struct {
	id       string
	raw      json.RawMessage
	archived bool
}

func (s conversationSummary) resumeHint() string {
	var data struct {
		UpdateTime json.RawMessage `json:"update_time"`
	}
	if json.Unmarshal(s.raw, &data) != nil || !usableUpdateTime(data.UpdateTime) {
		return ""
	}
	return s.checkpointHint()
}

func (s conversationSummary) checkpointHint() string {
	var compact bytes.Buffer
	if json.Compact(&compact, s.raw) != nil {
		return ""
	}
	if s.archived {
		compact.WriteByte(1)
	} else {
		compact.WriteByte(0)
	}
	sum := sha256.Sum256(compact.Bytes())
	return hex.EncodeToString(sum[:])
}

func usableUpdateTime(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	if raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return false
		}
		_, err := time.Parse(time.RFC3339Nano, value)
		return err == nil
	}
	value, err := strconv.ParseFloat(string(raw), 64)
	return err == nil && !math.IsInf(value, 0) && !math.IsNaN(value)
}

type listPage struct {
	Items         []json.RawMessage `json:"items"`
	Conversations []json.RawMessage `json:"conversations"`
	Data          []json.RawMessage `json:"data"`
	Total         *int              `json:"total"`
	Limit         int               `json:"limit"`
}

func parseListPage(body json.RawMessage) (listPage, error) {
	if !utf8.Valid(body) {
		return listPage{}, errors.New("ChatGPT returned invalid UTF-8 in the conversation list")
	}
	var page listPage
	if json.Unmarshal(body, &page) == nil {
		for _, rows := range [][]json.RawMessage{page.Items, page.Conversations, page.Data} {
			if rows != nil {
				if page.Total != nil && *page.Total < 0 {
					return listPage{}, errors.New("ChatGPT returned an invalid conversation count")
				}
				page.Items = rows
				return page, nil
			}
		}
	}
	var rows []json.RawMessage
	if json.Unmarshal(body, &rows) == nil && rows != nil {
		return listPage{Items: rows}, nil
	}
	return listPage{}, errors.New("ChatGPT returned an unexpected conversation list. The private history format may have changed")
}

type conversationIdentity struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
}

func (c *chatClient) list(ctx context.Context) ([]conversationSummary, error) {
	out := make([]conversationSummary, 0)
	seen := make(map[string]bool)
	for _, archived := range []bool{false, true} {
		rows, err := c.listByArchiveState(ctx, archived)
		if err != nil {
			state := "active"
			if archived {
				state = "archived"
			}
			return nil, fmt.Errorf("could not retrieve %s conversation list: %w", state, err)
		}
		for _, row := range rows {
			if !seen[row.id] {
				seen[row.id] = true
				out = append(out, row)
			}
		}
	}
	return out, nil
}

func (c *chatClient) listByArchiveState(ctx context.Context, archived bool) ([]conversationSummary, error) {
	var result []conversationSummary
	seen := make(map[string]bool)
	for offset := 0; ; {
		query := url.Values{
			"offset":      {strconv.Itoa(offset)},
			"limit":       {strconv.Itoa(pageSize)},
			"order":       {"updated"},
			"is_archived": {strconv.FormatBool(archived)},
		}
		body, err := c.get(ctx, "/backend-api/conversations?"+query.Encode())
		if err != nil {
			return nil, err
		}
		page, err := parseListPage(body)
		if err != nil {
			return nil, err
		}
		previousCount := len(result)
		for _, raw := range page.Items {
			var summary conversationIdentity
			if json.Unmarshal(raw, &summary) != nil {
				return nil, errors.New("ChatGPT returned an unexpected conversation summary")
			}
			id := summary.ID
			if id == "" {
				id = summary.ConversationID
			}
			if !conversationID.MatchString(id) {
				return nil, errors.New("ChatGPT returned a conversation summary without a valid UUID")
			}
			id = strings.ToLower(id)
			if !seen[id] {
				seen[id] = true
				result = append(result, conversationSummary{id: id, raw: raw, archived: archived})
			}
		}
		offset += len(page.Items)
		if len(page.Items) > 0 && len(result) == previousCount {
			return nil, errors.New("ChatGPT returned a repeated conversation page. Reload ChatGPT and rerun the command")
		}
		limit := pageSize
		if page.Limit > 0 && page.Limit < limit {
			limit = page.Limit
		}
		if page.Total == nil && len(page.Items) < limit {
			return result, nil
		}
		if page.Total != nil && offset >= *page.Total {
			if len(result) < *page.Total {
				return nil, errors.New("ChatGPT returned fewer distinct conversations than reported. Reload ChatGPT and rerun the command")
			}
			return result, nil
		}
		if len(page.Items) == 0 {
			return nil, errors.New("ChatGPT returned an empty page before the reported conversation count. Reload ChatGPT and rerun the command")
		}
	}
}

func (c *chatClient) view(ctx context.Context, id string) (json.RawMessage, error) {
	if !conversationID.MatchString(id) {
		return nil, errors.New("conversation ID must be a UUID")
	}
	body, err := c.get(ctx, "/backend-api/conversation/"+strings.ToLower(id))
	if err != nil {
		return nil, err
	}
	detailID, err := parseConversationDetail(body)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(detailID, id) {
		return nil, errors.New("ChatGPT returned a different conversation UUID. The private history format may have changed")
	}
	return body, nil
}

func parseConversationDetail(body []byte) (string, error) {
	var detail struct {
		conversationIdentity
		Mapping json.RawMessage `json:"mapping"`
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &detail) != nil {
		return "", errors.New("unexpected conversation JSON. The private history format may have changed")
	}
	detailID := detail.ConversationID
	if detailID == "" {
		detailID = detail.ID
	}
	if !conversationID.MatchString(detailID) || len(detail.Mapping) == 0 || detail.Mapping[0] != '{' {
		return "", errors.New("conversation detail is missing a valid UUID or mapping. The private history format may have changed")
	}
	return strings.ToLower(detailID), nil
}
