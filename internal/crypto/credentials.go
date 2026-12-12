package crypto

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AccountCredentials stores either password/app-password credentials or OAuth2 tokens
// encrypted inside accounts.encrypted_credentials. It is never serialized to HTTP responses.
type AccountCredentials struct {
	Username     string    `json:"username,omitempty"`
	Password     string    `json:"password,omitempty"`
	Provider     string    `json:"provider,omitempty"`
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Expiry       time.Time `json:"expiry,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	BoundEmail   string    `json:"bound_email,omitempty"`
}

// HasPassword reports whether non-empty password credentials are stored.
func (c *AccountCredentials) HasPassword() bool {
	return c != nil && c.Password != ""
}

// HasOAuthToken reports whether an OAuth2 access or refresh token is stored.
func (c *AccountCredentials) HasOAuthToken() bool {
	return c != nil && (c.RefreshToken != "" || c.AccessToken != "")
}

// EncryptCredentials marshals creds as JSON and encrypts it using AES-256-GCM.
func (c *Cipher) EncryptCredentials(creds *AccountCredentials) (string, error) {
	if creds == nil {
		return "", errors.New("credentials must not be nil")
	}
	raw, err := json.Marshal(creds)
	if err != nil {
		return "", fmt.Errorf("marshal credentials: %w", err)
	}
	return c.Encrypt(raw)
}

// DecryptCredentials decrypts an encrypted_credentials column value into AccountCredentials.
func (c *Cipher) DecryptCredentials(encoded string) (*AccountCredentials, error) {
	if strings.TrimSpace(encoded) == "" {
		return nil, errors.New("empty encrypted credentials")
	}
	raw, err := c.Decrypt(encoded)
	if err != nil {
		return nil, err
	}
	var creds AccountCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("unmarshal credentials: %w", err)
	}
	return &creds, nil
}
