package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	firstID  = "11111111-1111-4111-8111-111111111111"
	secondID = "22222222-2222-4222-8222-222222222222"
)

func TestFileBackedCodexAuthUsesExistingLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	t.Setenv("CODEX_HOME", filepath.Dir(path))
	encodeClaims := func(payload string) string {
		return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
	}
	idToken := encodeClaims(`{"https://api.openai.com/auth":{"chatgpt_account_id":"id-token-account"}}`)
	accessToken := encodeClaims(`{"chatgpt_account_id":"access-token-account"}`)
	data := []byte(fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"unused"}}`, accessToken, idToken))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadCredentials()
	if err != nil || got.accountID != "id-token-account" || got.accessToken != accessToken {
		t.Fatalf("did not read the Codex login with the ID token account: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, data) {
		t.Fatalf("reading the login modified auth.json: %v", err)
	}

	const fixedTime = 1_800_000_000
	nearExpiry := encodeClaims(fmt.Sprintf(`{"exp":%d,"chatgpt_account_id":"account"}`, fixedTime+59))
	for _, tt := range []struct{ input, want string }{
		{`{"auth_mode":"apikey","OPENAI_API_KEY":"fake-secret"}`, "API key"},
		{fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q}}`, nearExpiry), "expired"},
		{`{"auth_mode":"chatgpt","tokens":{"access_token":"fake-secret\nheader","account_id":"account"}}`, "invalid"},
	} {
		_, err := parseCredentials([]byte(tt.input), time.Unix(fixedTime, 0))
		if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "fake-secret") {
			t.Errorf("expected a safe error mentioning %q", tt.want)
		}
	}
}

func chatTestClient(t *testing.T, handler http.HandlerFunc) *chatClient {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer test-access-token" ||
			r.Header.Get("ChatGPT-Account-ID") != "test-account-id" {
			t.Error("expected a GET request authenticated to the selected account")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client := newChatClient(credentials{accessToken: "test-access-token", accountID: "test-account-id"})
	if client.origin != "https://chatgpt.com" {
		t.Fatal("production origin must be fixed to ChatGPT")
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := client.http.Transport.(*http.Transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	t.Cleanup(transport.CloseIdleConnections)
	client.origin = server.URL
	return client
}

func TestListIncludesAllActiveAndArchivedPages(t *testing.T) {
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/backend-api/conversations" || query.Get("limit") != strconv.Itoa(pageSize) || query.Get("order") != "updated" {
			t.Errorf("unexpected list request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		switch {
		case query.Get("is_archived") == "false" && query.Get("offset") == "0":
			rows := make([]map[string]string, 0, pageSize)
			for i := 0; i < pageSize; i++ {
				rows = append(rows, map[string]string{"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": rows})
		case query.Get("is_archived") == "false" && query.Get("offset") == strconv.Itoa(pageSize):
			fmt.Fprintf(w, `{"items":[{"id":%q,"title":"last active","future":{"value":7}}]}`, firstID)
		case query.Get("is_archived") == "true" && query.Get("offset") == "0":
			fmt.Fprintf(w, `{"items":[{"id":%q,"title":"duplicate"}],"total":2}`, firstID)
		case query.Get("is_archived") == "true" && query.Get("offset") == "1":
			fmt.Fprintf(w, `{"items":[{"id":%q,"title":"archived"}],"total":2}`, secondID)
		default:
			t.Errorf("unexpected list page %s", r.URL)
			http.NotFound(w, r)
		}
	})
	var output bytes.Buffer
	err := run(context.Background(), []string{"list", "--from", "chatgpt"}, &output, func() (*chatClient, error) {
		return client, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		ID     string              `json:"id"`
		Title  string              `json:"title"`
		Future struct{ Value int } `json:"future"`
	}
	if err := json.Unmarshal(output.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	for _, row := range rows {
		counts[row.ID]++
		if row.ID == firstID && (row.Title != "last active" || row.Future.Value != 7) {
			t.Errorf("second active page lost fields: %+v", row)
		}
		if row.ID == secondID && row.Title != "archived" {
			t.Errorf("unexpected archived result: %+v", row)
		}
	}
	if len(rows) != pageSize+2 || counts[firstID] != 1 || counts[secondID] != 1 {
		t.Errorf("got %d rows, with %d last active and %d archived items", len(rows), counts[firstID], counts[secondID])
	}
}

func TestViewReadsOnlyTheRequestedConversation(t *testing.T) {
	const detail = `{"conversation_id":"` + firstID + `","mapping":{"root":{"children":["side-branch"]}},"future":true}`
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/conversation/"+firstID || r.URL.RawQuery != "" {
			t.Errorf("unexpected detail request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, detail)
	})
	var output bytes.Buffer
	err := run(context.Background(), []string{"view", firstID, "--from", "chatgpt"}, &output, func() (*chatClient, error) {
		return client, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, output.Bytes()); err != nil || compact.String() != detail {
		t.Fatalf("detail is incomplete or invalid: %s (%v)", output.String(), err)
	}
}

func TestHelpAndInvalidConversationIDNeedNoCredentials(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"view", "../conversations"}} {
		var output bytes.Buffer
		err := run(context.Background(), args, &output, func() (*chatClient, error) {
			t.Fatalf("%v tried to open the authenticated client", args)
			return nil, nil
		})
		if args[0] == "--help" && (err != nil || output.Len() == 0) {
			t.Errorf("help returned %v and %q", err, output.String())
		}
		if args[0] == "view" && err == nil {
			t.Error("an invalid conversation ID must fail")
		}
	}
}

func TestChatClientDoesNotFollowRedirectsOrPrintResponseBodies(t *testing.T) {
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the client followed a redirect")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(redirectTarget.Close)

	for _, status := range []int{http.StatusFound, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", redirectTarget.URL)
				w.WriteHeader(status)
				fmt.Fprint(w, `{"detail":"test-access-token test-account-id private response body"}`)
			})
			_, err := client.view(context.Background(), firstID)
			if err == nil {
				t.Fatal("expected HTTP failure")
			}
			for _, secret := range []string{"test-access-token", "test-account-id", "private response body", redirectTarget.URL} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("HTTP error exposed an untrusted response value")
				}
			}
		})
	}
}

func TestExportWritesOnlyCompleteConversationsBeforeFailure(t *testing.T) {
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/conversations":
			if r.URL.Query().Get("is_archived") == "true" {
				fmt.Fprint(w, `{"items":[]}`)
				return
			}
			fmt.Fprintf(w, `{"items":[{"id":%q},{"id":%q}]}`, firstID, secondID)
		case "/backend-api/conversation/" + firstID:
			fmt.Fprintf(w, "{\n  \"id\": %q,\n  \"mapping\": {},\n  \"future\": true\n}", firstID)
		case "/backend-api/conversation/" + secondID:
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Errorf("unexpected export request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	var output bytes.Buffer
	err := run(context.Background(), []string{"export"}, &output, func() (*chatClient, error) {
		return client, nil
	})
	if err == nil {
		t.Fatal("export must report the failed detail request")
	}
	if bytes.Count(output.Bytes(), []byte{'\n'}) != 1 || !bytes.HasSuffix(output.Bytes(), []byte{'\n'}) {
		t.Fatalf("expected one complete JSON Lines record, got %q", output.String())
	}
	var detail struct {
		ID     string `json:"id"`
		Future bool   `json:"future"`
	}
	if err := json.Unmarshal(output.Bytes(), &detail); err != nil || detail.ID != firstID || !detail.Future {
		t.Fatalf("export lost the completed detail: %s (%v)", output.String(), err)
	}
}
