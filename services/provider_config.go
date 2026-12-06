// Package services — provider_config.go: encrypted workspace provider settings.
package services

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ProviderConfig separates display-safe settings from encrypted credentials.
type ProviderConfig struct {
	WorkspaceID uuid.UUID
	Channel     string
	Provider    string
	Enabled     bool
	Public      map[string]string
	Secrets     map[string]string
	Configured  bool
	UpdatedAt   time.Time
}

// ProviderStore encrypts credentials with AES-GCM. Ciphertext is bound to the
// workspace and channel so it cannot be replayed under another client.
type ProviderStore struct {
	db  *Pool
	key []byte
}

func NewProviderStore(db *Pool, configuredKey, jwtFallback string) *ProviderStore {
	key := []byte(strings.TrimSpace(configuredKey))
	if decoded, err := base64.StdEncoding.DecodeString(string(key)); err == nil && len(decoded) == 32 {
		key = decoded
	} else if len(key) == 0 {
		key = []byte(jwtFallback + ":notification-provider-encryption")
	}
	digest := sha256.Sum256(key)
	return &ProviderStore{db: db, key: digest[:]}
}

func (s *ProviderStore) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *ProviderStore) seal(workspaceID uuid.UUID, channel string, values map[string]string) (ciphertext, nonce []byte, err error) {
	if len(values) == 0 {
		return nil, nil, nil
	}
	plain, err := json.Marshal(values)
	if err != nil {
		return nil, nil, err
	}
	aead, err := s.aead()
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	aad := []byte(workspaceID.String() + ":" + channel)
	return aead.Seal(nil, nonce, plain, aad), nonce, nil
}

func (s *ProviderStore) open(workspaceID uuid.UUID, channel string, ciphertext, nonce []byte) (map[string]string, error) {
	values := map[string]string{}
	if len(ciphertext) == 0 {
		return values, nil
	}
	aead, err := s.aead()
	if err != nil {
		return nil, err
	}
	if len(nonce) != aead.NonceSize() {
		return nil, fmt.Errorf("decrypt provider credentials: invalid nonce length %d", len(nonce))
	}
	plain, err := aead.Open(nil, nonce, ciphertext, []byte(workspaceID.String()+":"+channel))
	if err != nil {
		return nil, fmt.Errorf("decrypt provider credentials: %w", err)
	}
	if err := json.Unmarshal(plain, &values); err != nil {
		return nil, err
	}
	return values, nil
}

// Get returns pgx.ErrNoRows when a channel has not been configured.
func (s *ProviderStore) Get(ctx context.Context, workspaceID uuid.UUID, channel string) (ProviderConfig, error) {
	config := ProviderConfig{WorkspaceID: workspaceID, Channel: channel, Public: map[string]string{}}
	var public string
	var ciphertext, nonce []byte
	err := s.db.QueryRow(ctx, `SELECT provider,enabled,public_config::text,COALESCE(secret_ciphertext,''),COALESCE(secret_nonce,''),updated_at
		FROM notification_provider_configs WHERE workspace_id=$1 AND channel=$2`, workspaceID, channel).
		Scan(&config.Provider, &config.Enabled, &public, &ciphertext, &nonce, &config.UpdatedAt)
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal([]byte(public), &config.Public); err != nil {
		return config, err
	}
	config.Configured = len(ciphertext) > 0
	config.Secrets, err = s.open(workspaceID, channel, ciphertext, nonce)
	return config, err
}

// Save preserves existing secrets when the incoming secret map is empty. This
// lets administrators update sender details without re-entering API keys.
func (s *ProviderStore) Save(ctx context.Context, config ProviderConfig, actorID uuid.UUID) error {
	ciphertext, nonce, err := s.seal(config.WorkspaceID, config.Channel, config.Secrets)
	if err != nil {
		return err
	}
	public, err := json.Marshal(config.Public)
	if err != nil {
		return err
	}
	// The dataservice wire protocol JSON-encodes []byte as base64 strings.
	// Decode explicitly so PostgreSQL stores raw bytes rather than base64 text.
	_, err = s.db.Exec(ctx, `INSERT INTO notification_provider_configs
		(workspace_id,channel,provider,enabled,public_config,secret_ciphertext,secret_nonce,created_by,updated_by)
		VALUES($1,$2,$3,$4,$5,decode($6,'base64'),decode($7,'base64'),$8,$8)
		ON CONFLICT(workspace_id,channel) DO UPDATE SET provider=EXCLUDED.provider,enabled=EXCLUDED.enabled,
		public_config=EXCLUDED.public_config,secret_ciphertext=COALESCE(EXCLUDED.secret_ciphertext,notification_provider_configs.secret_ciphertext),
		secret_nonce=COALESCE(EXCLUDED.secret_nonce,notification_provider_configs.secret_nonce),updated_by=EXCLUDED.updated_by,updated_at=now()`,
		config.WorkspaceID, config.Channel, config.Provider, config.Enabled, string(public), ciphertext, nonce, actorID)
	return err
}

// ConfiguredOrDefault returns a disabled config instead of an error for a
// channel that has never been saved.
func (s *ProviderStore) ConfiguredOrDefault(ctx context.Context, workspaceID uuid.UUID, channel, provider string) (ProviderConfig, error) {
	config, err := s.Get(ctx, workspaceID, channel)
	if err == pgx.ErrNoRows {
		return ProviderConfig{WorkspaceID: workspaceID, Channel: channel, Provider: provider, Public: map[string]string{}, Secrets: map[string]string{}}, nil
	}
	return config, err
}
