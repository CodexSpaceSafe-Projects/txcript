package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestArchiveRefreshRequiresSameUserAndWorkspace(t *testing.T) {
	original := credentials{accessToken: "first-token", accountID: "workspace", userID: "user-a"}
	for _, tc := range []struct {
		name   string
		fresh  credentials
		replay bool
	}{
		{"same user", credentials{accessToken: "new-token", accountID: "workspace", userID: "user-a"}, true},
		{"different user", credentials{accessToken: "new-token", accountID: "workspace", userID: "user-b"}, false},
		{"different workspace", credentials{accessToken: "new-token", accountID: "other", userID: "user-a"}, false},
		{"missing or conflicted user", credentials{accessToken: "new-token", accountID: "workspace"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("Authorization") != "Bearer new-token" {
					t.Error("second request did not use refreshed credentials")
				}
				fmt.Fprintf(w, `{"id":%q,"mapping":{}}`, firstID)
			}))
			defer server.Close()
			client := newChatClient(original)
			client.origin, client.http.Transport = server.URL, server.Client().Transport
			client.reloadAuth = func() (credentials, error) { return tc.fresh, nil }
			if _, err := client.pinArchiveScope(); err != nil {
				t.Fatal(err)
			}
			_, err := client.view(context.Background(), firstID)
			if tc.replay && (requests.Load() != 2 || err != nil) ||
				!tc.replay && (requests.Load() != 1 || err == nil) {
				t.Fatalf("unexpected request count %d and error %v", requests.Load(), err)
			}
		})
	}
}

func TestArchiveScopeClaims(t *testing.T) {
	encode := func(payload string) string {
		return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
	}
	payload := func(key, user string) string {
		return fmt.Sprintf(`{"https://api.openai.com/auth":{%q:%q}}`, key, user)
	}
	var firstScope string
	for _, tc := range []struct{ id, access, wantUser string }{
		{payload("chatgpt_user_id", "same-user"), "opaque", "same-user"},
		{payload("user_id", "same-user"), payload("chatgpt_user_id", "same-user"), "same-user"},
		{payload("chatgpt_user_id", "same-user"), payload("chatgpt_user_id", "other-user"), ""},
		{payload("chatgpt_user_id", "same-user"), `{"https://api.openai.com/auth":{"chatgpt_user_id":"other-user","user_id":123}}`, ""},
		{"{}", payload("chatgpt_user_id", "same-user"), ""},
	} {
		body := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"account_id":"account","access_token":%q,"id_token":%q}}`, encode(tc.access), encode(tc.id))
		got, err := parseCredentials([]byte(body), time.Now())
		if err != nil || got.userID != tc.wantUser {
			t.Fatalf("unexpected parsed identity or error: %v", err)
		}
		scope, err := got.archiveScope()
		if tc.wantUser == "" {
			if err == nil {
				t.Fatal("unbound identity received an archive scope")
			}
			continue
		}
		if err != nil || len(scope) != 64 || (firstScope != "" && firstScope != scope) {
			t.Fatalf("unexpected archive scope result: %v", err)
		}
		firstScope = scope
	}
}

func TestArchiveResumeHint(t *testing.T) {
	hint := func(summary string, archived bool) string {
		return (conversationSummary{raw: json.RawMessage(summary), archived: archived}).resumeHint()
	}
	baseline := hint(`{"title":"A","update_time":100}`, false)
	if baseline == "" || baseline != hint(`{ "title": "A", "update_time": 100 }`, false) {
		t.Fatal("whitespace should not change a usable hint")
	}
	if baseline == hint(`{"title":"B","update_time":100}`, false) ||
		baseline == hint(`{"title":"A","update_time":101}`, false) ||
		baseline == hint(`{"title":"A","update_time":100}`, true) {
		t.Fatal("summary, time, or archive-state change reused the hint")
	}
	if hint(`{"update_time":"2026-12-14T00:00:00Z"}`, false) == "" {
		t.Fatal("missing RFC3339 hint")
	}
	for _, summary := range []string{`{}`, `{"update_time":null}`, `{"update_time":"Invalid"}`, `{"update_time":1e999}`} {
		if hint(summary, false) != "" {
			t.Fatalf("unexpected hint for %s", summary)
		}
	}
}
