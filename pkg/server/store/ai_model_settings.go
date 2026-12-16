package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"yce/pkg/server/secretbox"
)

// The seal purpose and context bind the ciphertext to this one column. Copying
// it to another sealed column, or opening it with a different purpose, fails
// authentication instead of yielding the credential.
const (
	aiModelAPIKeyPurpose = "ai_model.api_key"
	aiModelAPIKeyContext = "ai_model_settings:singleton"
)

// ErrAIModelSettingsConflict reports a save that lost a revision race. Its own
// error rather than the platform settings one because the two sections carry
// independent revisions: reporting a conflict on the wrong section would tell
// an operator to reload a form nobody changed.
var (
	ErrAIModelSettingsConflict      = errors.New("AI model settings revision conflict")
	ErrAIModelSettingsNotConfigured = errors.New("AI model endpoint is not configured")
)

// AIModelSettings is the stored row, API Key included. It is the only shape
// that carries the credential; everything above this package works with a
// projection that reports whether a key is set instead of what it is.
//
// APIKey is decrypted in this package from api_key_sealed and exists only for
// the model client. APIKeyKeyVersion names the master key that protects it and
// is safe to report: it identifies the key without describing it.
type AIModelSettings struct {
	Enabled             bool
	BaseURL             string
	Model               string
	APIProtocol         string
	APIKey              string
	APIKeyKeyVersion    string
	ContextWindowTokens int32
	MaxOutputTokens     int32
	RequestTimeout      time.Duration
	Revision            int64

	UpdatedByUserID string
	UpdatedAt       time.Time
}

// UpdateAIModelSettingsParams is a whole-section write: this section is one
// form, saved by one button, and the endpoint, the model name and the key are
// only meaningful together.
//
// APIKey is the exception, and it is a three-state field: nil keeps the stored
// key, which is what a save that did not touch the field must do given the
// value is never sent back to the browser to be echoed; a pointer to an empty
// string clears it, which is how an operator moves to an endpoint that takes no
// credential; anything else replaces it.
type UpdateAIModelSettingsParams struct {
	BaseURL             string
	Model               string
	APIProtocol         string
	APIKey              *string
	ContextWindowTokens int32
	MaxOutputTokens     int32
	RequestTimeout      time.Duration
	ExpectedRevision    int64
	ActorUserID         string
	Now                 time.Time
}

type SetAIModelEnabledParams struct {
	Enabled          bool
	ExpectedRevision int64
	ActorUserID      string
	Now              time.Time
}

type AIModelSettingsStore struct {
	pool   *pgxpool.Pool
	sealer *secretbox.Keyring
}

// NewAIModelSettingsStore takes the master keyring because writes seal the
// credential. A nil keyring is not "store in the clear": any write carrying a
// credential, and any read of a sealed one, fails instead.
func NewAIModelSettingsStore(
	pool *pgxpool.Pool,
	sealer *secretbox.Keyring,
) *AIModelSettingsStore {
	return &AIModelSettingsStore{pool: pool, sealer: sealer}
}

const aiModelSettingsColumns = `
    enabled,
    base_url,
    model,
    api_protocol,
    api_key,
    COALESCE(api_key_sealed, ''),
    context_window_tokens,
    max_output_tokens,
    request_timeout_seconds,
    revision,
    COALESCE(updated_by_user_id::text, ''),
    updated_at`

func scanAIModelSettings(
	row pgx.Row,
	sealer *secretbox.Keyring,
) (AIModelSettings, error) {
	var settings AIModelSettings
	var requestTimeoutSeconds int32
	var sealedKey string
	err := row.Scan(
		&settings.Enabled,
		&settings.BaseURL,
		&settings.Model,
		&settings.APIProtocol,
		&settings.APIKey,
		&sealedKey,
		&settings.ContextWindowTokens,
		&settings.MaxOutputTokens,
		&requestTimeoutSeconds,
		&settings.Revision,
		&settings.UpdatedByUserID,
		&settings.UpdatedAt,
	)
	if err != nil {
		return AIModelSettings{}, err
	}
	settings.RequestTimeout = time.Duration(requestTimeoutSeconds) * time.Second
	if sealedKey != "" {
		if sealer == nil {
			return AIModelSettings{}, errors.New("AI model credential is sealed but no master key is configured")
		}
		opened, err := sealer.Open(
			aiModelAPIKeyPurpose,
			aiModelAPIKeyContext,
			sealedKey,
		)
		if err != nil {
			return AIModelSettings{}, fmt.Errorf("decrypt AI model credential: %w", err)
		}
		settings.APIKey = string(opened)
		if version, ok := secretbox.EnvelopeVersion(sealedKey); ok {
			settings.APIKeyKeyVersion = version
		}
	}
	return settings, nil
}

func (store *AIModelSettingsStore) GetAIModelSettings(
	ctx context.Context,
) (AIModelSettings, error) {
	settings, err := scanAIModelSettings(store.pool.QueryRow(ctx, `SELECT `+
		aiModelSettingsColumns+`
FROM ai_model_settings
WHERE singleton = true`), store.sealer)
	if err != nil {
		return AIModelSettings{}, fmt.Errorf("get AI model settings: %w", err)
	}
	return settings, nil
}

// GetAIModelEgressBaseURL reads only the configured endpoint URL for the
// dynamic egress publisher. It never decrypts or returns the credential.
func (store *AIModelSettingsStore) GetAIModelEgressBaseURL(
	ctx context.Context,
) (string, error) {
	var baseURL string
	if err := store.pool.QueryRow(ctx, `
SELECT base_url
FROM ai_model_settings
WHERE singleton = true`).Scan(&baseURL); err != nil {
		return "", fmt.Errorf("get AI model egress base URL: %w", err)
	}
	return baseURL, nil
}

// UpdateAIModelSettings writes the section under a revision check and returns
// the stored row, so the caller reports what was written rather than what it
// asked for.
func (store *AIModelSettingsStore) UpdateAIModelSettings(
	ctx context.Context,
	input UpdateAIModelSettingsParams,
) (AIModelSettings, error) {
	var sealedKey *string
	if input.APIKey != nil {
		value := ""
		if *input.APIKey != "" {
			if store.sealer == nil {
				return AIModelSettings{}, errors.New(
					"cannot store an AI model credential without a master key",
				)
			}
			sealed, err := store.sealer.Seal(
				aiModelAPIKeyPurpose,
				aiModelAPIKeyContext,
				[]byte(*input.APIKey),
			)
			if err != nil {
				return AIModelSettings{}, fmt.Errorf("seal AI model credential: %w", err)
			}
			value = sealed
		}
		sealedKey = &value
	}
	settings, err := scanAIModelSettings(store.pool.QueryRow(ctx, `
UPDATE ai_model_settings
SET base_url = $1,
    model = $2,
    api_protocol = $3,
    api_key = CASE WHEN $4::text IS NULL THEN api_key ELSE '' END,
    api_key_sealed = CASE
        WHEN $4::text IS NULL THEN api_key_sealed
        WHEN $11::text = '' THEN NULL
        ELSE $11::text
    END,
    context_window_tokens = $5,
    max_output_tokens = $6,
    request_timeout_seconds = $7,
    revision = revision + 1,
    updated_by_user_id = $8,
    updated_at = $9
WHERE singleton = true
  AND revision = $10
  AND (NOT enabled OR ($1 <> '' AND $2 <> ''))
RETURNING `+aiModelSettingsColumns,
		input.BaseURL,
		input.Model,
		input.APIProtocol,
		input.APIKey,
		input.ContextWindowTokens,
		input.MaxOutputTokens,
		int32(input.RequestTimeout/time.Second),
		input.ActorUserID,
		input.Now,
		input.ExpectedRevision,
		sealedKey,
	), store.sealer)
	if err != nil {
		// The row is seeded by the migration and never deleted, so no rows
		// returned means the revision moved. There is no "not found" case to
		// separate out.
		if errors.Is(err, pgx.ErrNoRows) {
			return AIModelSettings{}, store.classifyAIModelSettingsWrite(ctx, input.ExpectedRevision)
		}
		return AIModelSettings{}, fmt.Errorf("update AI model settings: %w", err)
	}
	return settings, nil
}

// SetAIModelEnabled changes only the runtime gate. Configuration drafts and
// their save button never carry this state, so toggling takes effect with one
// dedicated request and one revision check.
func (store *AIModelSettingsStore) SetAIModelEnabled(
	ctx context.Context, input SetAIModelEnabledParams,
) (AIModelSettings, error) {
	settings, err := scanAIModelSettings(store.pool.QueryRow(ctx, `
UPDATE ai_model_settings
SET enabled = $1,
    revision = revision + 1,
    updated_by_user_id = $2,
    updated_at = $3
WHERE singleton = true AND revision = $4
  AND (NOT $1 OR (base_url <> '' AND model <> ''))
RETURNING `+aiModelSettingsColumns,
		input.Enabled, input.ActorUserID, input.Now, input.ExpectedRevision,
	), store.sealer)
	if errors.Is(err, pgx.ErrNoRows) {
		return AIModelSettings{}, store.classifyAIModelSettingsWrite(ctx, input.ExpectedRevision)
	}
	if err != nil {
		return AIModelSettings{}, fmt.Errorf("set AI model enabled: %w", err)
	}
	return settings, nil
}

func (store *AIModelSettingsStore) classifyAIModelSettingsWrite(
	ctx context.Context, expectedRevision int64,
) error {
	var revision int64
	if err := store.pool.QueryRow(ctx, `
SELECT revision FROM ai_model_settings WHERE singleton = true`).Scan(&revision); err != nil {
		return fmt.Errorf("classify AI model settings write: %w", err)
	}
	if revision != expectedRevision {
		return ErrAIModelSettingsConflict
	}
	return ErrAIModelSettingsNotConfigured
}

// AIModelCredentialProtection reports what startup protection changed.
type AIModelCredentialProtection struct {
	SealedLegacy bool
	Rotated      bool
}

// ProtectStoredAPIKey moves a legacy plaintext credential into the sealed
// column and re-seals one sealed with a previous key.
//
// It runs at startup before any model request can be served. The row lock makes
// two Server processes starting at once harmless: the second finds the column
// already sealed and does nothing. A failure is returned rather than logged and
// ignored, because leaving a credential in the clear after an upgrade is the
// one outcome this migration exists to prevent.
func (store *AIModelSettingsStore) ProtectStoredAPIKey(
	ctx context.Context,
) (AIModelCredentialProtection, error) {
	var result AIModelCredentialProtection
	if store.sealer == nil {
		return result, errors.New("master key is not configured")
	}
	transaction, err := store.pool.Begin(ctx)
	if err != nil {
		return result, fmt.Errorf("begin AI model credential protection: %w", err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	var plaintext, sealed string
	if err := transaction.QueryRow(ctx, `
SELECT api_key, COALESCE(api_key_sealed, '')
FROM ai_model_settings
WHERE singleton = true
FOR UPDATE`).Scan(&plaintext, &sealed); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, nil
		}
		return result, fmt.Errorf("load AI model credential for protection: %w", err)
	}
	switch {
	case plaintext != "" && sealed != "":
		return result, errors.New(
			"AI model credential is stored in both the clear and sealed columns",
		)
	case plaintext != "":
		next, err := store.sealer.Seal(
			aiModelAPIKeyPurpose,
			aiModelAPIKeyContext,
			[]byte(plaintext),
		)
		if err != nil {
			return result, fmt.Errorf("seal legacy AI model credential: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
UPDATE ai_model_settings
SET api_key = '', api_key_sealed = $1
WHERE singleton = true`, next); err != nil {
			return result, fmt.Errorf("replace legacy AI model credential: %w", err)
		}
		result.SealedLegacy = true
	case sealed != "":
		// Authenticate every stored envelope, not only the ones marked for
		// rotation: a same-version ciphertext that was damaged, malformed or
		// written by an unknown version would otherwise be reported as
		// protected without ever being opened. The failure leaves the row
		// untouched and never echoes the credential or the ciphertext.
		opened, err := store.sealer.Open(
			aiModelAPIKeyPurpose,
			aiModelAPIKeyContext,
			sealed,
		)
		if err != nil {
			return result, fmt.Errorf("authenticate stored AI model credential: %w", err)
		}
		if !store.sealer.NeedsRotation(sealed) {
			break
		}
		next, err := store.sealer.Seal(
			aiModelAPIKeyPurpose,
			aiModelAPIKeyContext,
			opened,
		)
		if err != nil {
			return result, fmt.Errorf("re-seal AI model credential: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
UPDATE ai_model_settings
SET api_key_sealed = $1
WHERE singleton = true`, next); err != nil {
			return result, fmt.Errorf("rotate AI model credential: %w", err)
		}
		result.Rotated = true
	}
	if err := transaction.Commit(ctx); err != nil {
		return result, fmt.Errorf("commit AI model credential protection: %w", err)
	}
	return result, nil
}
