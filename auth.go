package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxAuthBytes = 1 << 20

type credentials struct {
	accessToken string
	accountID   string
	userID      string
}

func (c credentials) archiveScope() (string, error) {
	if !validCredentialHeader(c.accountID) || !validCredentialHeader(c.userID) ||
		strings.TrimSpace(c.accountID) == "" || strings.TrimSpace(c.userID) == "" {
		return "", errors.New("archive sync requires a stable Codex ChatGPT user and workspace. Run codex login with the intended account")
	}
	encoded, err := json.Marshal([3]string{chatGPTOrigin, c.accountID, c.userID})
	if err != nil {
		return "", errors.New("could not encode archive scope")
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

type codexAuth struct {
	Mode   string `json:"auth_mode"`
	Tokens *struct {
		AccessToken string  `json:"access_token"`
		AccountID   *string `json:"account_id"`
		IDToken     string  `json:"id_token"`
	} `json:"tokens"`
}

func loadCredentials() (credentials, error) {
	dir := os.Getenv("CODEX_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return credentials{}, errors.New("could not locate Codex's home directory")
		}
		dir = filepath.Join(home, ".codex")
	}
	file, err := os.Open(filepath.Join(dir, "auth.json"))
	if errors.Is(err, os.ErrNotExist) {
		return credentials{}, errors.New("Codex auth.json was not found. Check CODEX_HOME and Codex credential storage, then run codex login and choose ChatGPT sign-in")
	}
	if err != nil {
		return credentials{}, errors.New("could not open Codex auth.json. Check that the current user can read the file")
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxAuthBytes+1))
	if err != nil {
		return credentials{}, errors.New("could not read Codex auth.json")
	}
	return parseCredentials(data, time.Now())
}

func parseCredentials(data []byte, now time.Time) (credentials, error) {
	if len(data) > maxAuthBytes {
		return credentials{}, errors.New("Codex auth.json exceeds 1 MiB")
	}
	var auth *codexAuth
	if !utf8.Valid(data) || json.Unmarshal(data, &auth) != nil || auth == nil {
		return credentials{}, errors.New("Codex auth.json is malformed. Run codex login again")
	}
	switch auth.Mode {
	case "chatgpt":
	case "apikey":
		return credentials{}, errors.New("Codex is signed in with an API key. Run codex login and choose ChatGPT sign-in to read your conversations")
	default:
		return credentials{}, errors.New("Codex is not signed in with ChatGPT. Run codex login and choose ChatGPT sign-in")
	}
	if auth.Tokens == nil {
		return credentials{}, errors.New("Codex auth.json has no ChatGPT tokens. Run codex login again")
	}
	tokens := auth.Tokens
	if !validCredentialHeader(tokens.AccessToken) {
		return credentials{}, errors.New("Codex's stored ChatGPT access token is missing or invalid. Run codex login again")
	}
	accessClaims := tokenClaims(tokens.AccessToken)
	var expiry *int64
	if json.Unmarshal(accessClaims["exp"], &expiry) == nil && expiry != nil &&
		*expiry <= now.Add(time.Minute).Unix() {
		return credentials{}, errors.New("Codex's ChatGPT access token has expired or is about to expire. Open Codex to refresh it or run codex login")
	}
	idClaims := tokenClaims(tokens.IDToken)
	accountID := tokens.AccountID
	if accountID == nil {
		accountID = accountIDFromClaims(idClaims)
	}
	if accountID == nil {
		accountID = accountIDFromClaims(accessClaims)
	}
	if accountID == nil || !validCredentialHeader(*accountID) {
		return credentials{}, errors.New("Codex's stored ChatGPT account ID is missing or invalid. Run codex login again")
	}
	userID := userIDFromClaims(idClaims)
	if accessUser := userIDFromClaims(accessClaims); accessUser != "" && accessUser != userID {
		userID = ""
	}
	return credentials{accessToken: tokens.AccessToken, accountID: *accountID, userID: userID}, nil
}

func userIDFromClaims(claims map[string]json.RawMessage) string {
	var auth map[string]json.RawMessage
	if json.Unmarshal(claims["https://api.openai.com/auth"], &auth) != nil {
		return ""
	}
	raw := auth["chatgpt_user_id"]
	if len(raw) == 0 || string(raw) == "null" {
		raw = auth["user_id"]
	}
	var id string
	if json.Unmarshal(raw, &id) == nil && validCredentialHeader(id) {
		return id
	}
	return ""
}

func validCredentialHeader(value string) bool {
	return value != "" && strings.IndexFunc(value, unicode.IsControl) == -1
}

// Codex owns and refreshes these tokens. Claims only supply a local expiry
// hint and the account header. ChatGPT validates the bearer token on receipt.
func tokenClaims(token string) map[string]json.RawMessage {
	_, rest, found := strings.Cut(token, ".")
	if !found {
		return nil
	}
	payload, _, _ := strings.Cut(rest, ".")
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || !utf8.Valid(data) {
		return nil
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(data, &claims); err != nil {
		return nil
	}
	return claims
}

func accountIDFromClaims(claims map[string]json.RawMessage) *string {
	var accountID *string
	if json.Unmarshal(claims["chatgpt_account_id"], &accountID) == nil && accountID != nil {
		return accountID
	}
	var account map[string]json.RawMessage
	if json.Unmarshal(claims["https://api.openai.com/auth"], &account) != nil {
		return nil
	}
	if json.Unmarshal(account["chatgpt_account_id"], &accountID) != nil {
		return nil
	}
	return accountID
}
