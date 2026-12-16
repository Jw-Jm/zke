package store_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"yce/pkg/server/secretbox"
	"yce/pkg/server/store"
)

// The shipped preset is enabled but cannot reach the public endpoint without
// the one value only the deployment can provide: its API key. Asserted against
// a real database because the defaults live in the migration.
func TestAIModelSettingsShipPreset(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)

	settings, err := store.NewAIModelSettingsStore(pool, testAIModelKeyring(t)).GetAIModelSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The shipped state is one preset with no credential: an endpoint, the
	// Responses protocol and the model that endpoint serves.
	if !settings.Enabled || settings.BaseURL != "https://api.deepseek.com" ||
		settings.Model != "deepseek-v4-flash" || settings.APIProtocol != "responses" {
		t.Fatalf("AI model settings must ship as a usable preset: %+v", settings)
	}
	// The credential is the one thing only the deployment can supply, so it is
	// the one field the preset leaves empty.
	if settings.APIKey != "" {
		t.Fatal("AI model settings must not ship a credential")
	}
	if settings.RequestTimeout != 60*time.Second {
		t.Fatalf("unexpected default request timeout: %s", settings.RequestTimeout)
	}
	if settings.ContextWindowTokens != 262_144 || settings.MaxOutputTokens != 32_768 {
		t.Fatalf("unexpected model runtime defaults: %+v", settings)
	}
	if settings.Revision != 1 {
		t.Fatalf("unexpected initial revision: %d", settings.Revision)
	}
}

// A save that does not carry the key must not erase it, and one that carries an
// empty key must. Only a real database exercises the COALESCE that decides it.
func TestAIModelSettingsKeyIsKeptUnlessNamed(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	settingsStore := store.NewAIModelSettingsStore(pool, testAIModelKeyring(t))

	key := "sk-first"
	stored, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(1, &key))
	if err != nil {
		t.Fatal(err)
	}
	if stored.APIKey != key || stored.Revision != 2 {
		t.Fatalf("unexpected write: %+v", stored)
	}

	kept, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(stored.Revision, nil))
	if err != nil {
		t.Fatal(err)
	}
	if kept.APIKey != key {
		t.Fatalf("an update without a key must keep the stored one, got %q", kept.APIKey)
	}

	empty := ""
	cleared, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(kept.Revision, &empty))
	if err != nil {
		t.Fatal(err)
	}
	if cleared.APIKey != "" {
		t.Fatalf("an empty key must clear the stored one, got %q", cleared.APIKey)
	}
}

func TestAIModelSettingsRefuseAStaleRevision(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	settingsStore := store.NewAIModelSettingsStore(pool, testAIModelKeyring(t))

	if _, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(1, nil)); err != nil {
		t.Fatal(err)
	}
	_, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(1, nil))
	if !errors.Is(err, store.ErrAIModelSettingsConflict) {
		t.Fatalf("expected a revision conflict, got %v", err)
	}
}

// Enabled with nothing to call can only fail later, at the point where somebody
// is waiting for an answer. The Server refuses it too; this asserts that the
// database is not relying on the Server to do so.
func TestAIModelSettingsRefuseEnabledWithoutEndpoint(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)

	settingsStore := store.NewAIModelSettingsStore(pool, testAIModelKeyring(t))
	disabled, err := settingsStore.SetAIModelEnabled(ctx, store.SetAIModelEnabledParams{
		Enabled: false, ExpectedRevision: 1, ActorUserID: testActorUserID, Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	unconfiguredInput := aiModelUpdate(disabled.Revision, nil)
	unconfiguredInput.BaseURL = ""
	unconfiguredInput.Model = ""
	unconfigured, err := settingsStore.UpdateAIModelSettings(ctx, unconfiguredInput)
	if err != nil {
		t.Fatal(err)
	}
	_, err = settingsStore.SetAIModelEnabled(ctx, store.SetAIModelEnabledParams{
		Enabled:          true,
		ExpectedRevision: unconfigured.Revision,
		ActorUserID:      testActorUserID,
		Now:              time.Now().UTC(),
	})
	if !errors.Is(err, store.ErrAIModelSettingsNotConfigured) {
		t.Fatalf("enabling without an endpoint error = %v, want ErrAIModelSettingsNotConfigured", err)
	}
}

func TestAIModelEnabledIsAnIndependentRevisionedWrite(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	settingsStore := store.NewAIModelSettingsStore(pool, testAIModelKeyring(t))
	configured, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(1, nil))
	if err != nil {
		t.Fatal(err)
	}
	enabled, err := settingsStore.SetAIModelEnabled(ctx, store.SetAIModelEnabledParams{
		Enabled: true, ExpectedRevision: configured.Revision,
		ActorUserID: testActorUserID, Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !enabled.Enabled || enabled.Revision != configured.Revision+1 {
		t.Fatalf("enabled write = %+v", enabled)
	}
	updated, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(enabled.Revision, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Enabled {
		t.Fatal("saving endpoint settings must preserve enabled state")
	}
}

func aiModelUpdate(revision int64, apiKey *string) store.UpdateAIModelSettingsParams {
	return store.UpdateAIModelSettingsParams{
		BaseURL:             "https://inference.internal/v1",
		Model:               "qwen2.5-32b-instruct",
		APIProtocol:         "responses",
		APIKey:              apiKey,
		ContextWindowTokens: 256_000,
		MaxOutputTokens:     16_000,
		RequestTimeout:      60 * time.Second,
		ExpectedRevision:    revision,
		ActorUserID:         testActorUserID,
		Now:                 time.Now().UTC(),
	}
}

func testAIModelKeyring(t *testing.T) *secretbox.Keyring {
	t.Helper()
	ring, err := secretbox.New(bytes.Repeat([]byte{0x5a}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

// The stored column must not contain the credential, and a different master
// key must not be able to read it.
func TestAIModelCredentialIsSealedAtRest(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	ring := testAIModelKeyring(t)
	settingsStore := store.NewAIModelSettingsStore(pool, ring)

	key := "sk-at-rest-secret"
	if _, err := settingsStore.UpdateAIModelSettings(ctx, aiModelUpdate(1, &key)); err != nil {
		t.Fatal(err)
	}

	var plaintext, sealed string
	if err := pool.QueryRow(ctx, `
SELECT api_key, COALESCE(api_key_sealed, '')
FROM ai_model_settings WHERE singleton = true`).Scan(&plaintext, &sealed); err != nil {
		t.Fatal(err)
	}
	if plaintext != "" {
		t.Fatalf("plaintext credential column = %q, want empty", plaintext)
	}
	if sealed == "" || strings.Contains(sealed, key) {
		t.Fatalf("sealed credential = %q, want an opaque envelope", sealed)
	}

	other, err := secretbox.New(bytes.Repeat([]byte{0x11}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAIModelSettingsStore(pool, other).GetAIModelSettings(ctx); !errors.Is(err, secretbox.ErrUnknownKey) {
		t.Fatalf("read with a different master key error = %v, want ErrUnknownKey", err)
	}
}

// An upgraded database still has the credential in the old column. Startup has
// to move it, and do nothing the second time.
func TestProtectStoredAPIKeySealsLegacyValueOnce(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	ring := testAIModelKeyring(t)

	if _, err := pool.Exec(ctx, `
UPDATE ai_model_settings SET api_key = 'sk-legacy', api_key_sealed = NULL
WHERE singleton = true`); err != nil {
		t.Fatal(err)
	}
	settingsStore := store.NewAIModelSettingsStore(pool, ring)
	result, err := settingsStore.ProtectStoredAPIKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !result.SealedLegacy || result.Rotated {
		t.Fatalf("first protection = %+v", result)
	}
	settings, err := settingsStore.GetAIModelSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings.APIKey != "sk-legacy" || settings.APIKeyKeyVersion != ring.Version() {
		t.Fatalf("sealed settings = %+v", settings)
	}
	result, err = settingsStore.ProtectStoredAPIKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.SealedLegacy || result.Rotated {
		t.Fatalf("second protection repeated work: %+v", result)
	}
}

// Rotation reads with the previous key and writes with the current one, so a
// later start without the previous file still opens the credential.
func TestProtectStoredAPIKeyRotatesWithPreviousKey(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)

	oldKey := bytes.Repeat([]byte{0x31}, 32)
	newKey := bytes.Repeat([]byte{0x32}, 32)
	oldRing, err := secretbox.New(oldKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := "sk-rotates"
	if _, err := store.NewAIModelSettingsStore(pool, oldRing).UpdateAIModelSettings(
		ctx, aiModelUpdate(1, &key),
	); err != nil {
		t.Fatal(err)
	}

	rotating, err := secretbox.New(newKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	storeUnderRotation := store.NewAIModelSettingsStore(pool, rotating)
	result, err := storeUnderRotation.ProtectStoredAPIKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Rotated || result.SealedLegacy {
		t.Fatalf("rotation result = %+v", result)
	}

	currentOnly, err := secretbox.New(newKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := store.NewAIModelSettingsStore(pool, currentOnly).GetAIModelSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings.APIKey != key || settings.APIKeyKeyVersion != currentOnly.Version() {
		t.Fatalf("rotated settings = %+v", settings)
	}
}

// Every non-empty envelope is authenticated on startup, not only the ones a
// previous key produced. A same-version value that was damaged, malformed or
// written by an unknown version must fail without being rewritten, and the
// error must not describe what it protects. Restoring a readable value proves
// the failure left the row recoverable, and a second start repeats no work.
func TestProtectStoredAPIKeyAuthenticatesEverySealedValue(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ring := testAIModelKeyring(t)

	cases := []struct {
		name    string
		prepare func(ctx context.Context, pool *pgxpool.Pool, settingsStore *store.AIModelSettingsStore) error
		wantErr error
	}{
		{
			name: "damaged same version",
			prepare: func(
				ctx context.Context, pool *pgxpool.Pool, _ *store.AIModelSettingsStore,
			) error {
				sealed, err := sealedAIModelCredential(ctx, pool)
				if err != nil {
					return err
				}
				parts := strings.Split(sealed, ".")
				payload, err := base64.RawURLEncoding.DecodeString(parts[2])
				if err != nil {
					return err
				}
				payload[len(payload)-1] ^= 0x01
				damaged := parts[0] + "." + parts[1] + "." +
					base64.RawURLEncoding.EncodeToString(payload)
				return replaceSealedAIModelCredential(ctx, pool, damaged)
			},
			wantErr: secretbox.ErrCorrupt,
		},
		{
			name: "malformed envelope",
			prepare: func(
				ctx context.Context, pool *pgxpool.Pool, _ *store.AIModelSettingsStore,
			) error {
				return replaceSealedAIModelCredential(ctx, pool, "not-an-envelope")
			},
			wantErr: secretbox.ErrCorrupt,
		},
		{
			name: "unknown version",
			prepare: func(
				ctx context.Context, pool *pgxpool.Pool, _ *store.AIModelSettingsStore,
			) error {
				sealed, err := sealedAIModelCredential(ctx, pool)
				if err != nil {
					return err
				}
				keyID, ok := secretbox.EnvelopeVersion(sealed)
				if !ok {
					return errors.New("test credential is not a readable envelope")
				}
				return replaceSealedAIModelCredential(ctx, pool, "v9."+keyID+".AAAA")
			},
			wantErr: secretbox.ErrCorrupt,
		},
		{
			name: "unavailable key",
			prepare: func(
				ctx context.Context, pool *pgxpool.Pool, _ *store.AIModelSettingsStore,
			) error {
				other, err := secretbox.New(bytes.Repeat([]byte{0x11}, 32), nil)
				if err != nil {
					return err
				}
				_, err = store.NewAIModelSettingsStore(pool, other).UpdateAIModelSettings(
					ctx, aiModelUpdate(2, stringPointer("sk-unavailable-key")),
				)
				return err
			},
			wantErr: secretbox.ErrUnknownKey,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			pool := openIsolatedDatabase(t, ctx, databaseURL)
			applyMigrations(t, ctx, pool)
			settingsStore := store.NewAIModelSettingsStore(pool, ring)

			key := "sk-stored-credential"
			if _, err := settingsStore.UpdateAIModelSettings(
				ctx, aiModelUpdate(1, &key),
			); err != nil {
				t.Fatal(err)
			}
			if err := testCase.prepare(ctx, pool, settingsStore); err != nil {
				t.Fatal(err)
			}
			broken, err := sealedAIModelCredential(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}

			_, err = settingsStore.ProtectStoredAPIKey(ctx)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("protection error = %v, want %v", err, testCase.wantErr)
			}
			if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), broken) ||
				strings.Contains(err.Error(), "sk-unavailable-key") {
				t.Fatalf("protection error leaks the credential or its envelope: %v", err)
			}

			unchanged, err := sealedAIModelCredential(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			if unchanged != broken {
				t.Fatal("a failed protection rewrote the stored credential")
			}

			var revision int64
			if err := pool.QueryRow(ctx, `
SELECT revision FROM ai_model_settings WHERE singleton = true`).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			if _, err := settingsStore.UpdateAIModelSettings(
				ctx, aiModelUpdate(revision, stringPointer("sk-restored")),
			); err != nil {
				t.Fatal(err)
			}
			result, err := settingsStore.ProtectStoredAPIKey(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if result.SealedLegacy || result.Rotated {
				t.Fatalf("protection repeated work on a readable credential: %+v", result)
			}
			restarted, err := settingsStore.ProtectStoredAPIKey(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if restarted.SealedLegacy || restarted.Rotated {
				t.Fatalf("second start repeated work: %+v", restarted)
			}
			settings, err := settingsStore.GetAIModelSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if settings.APIKey != "sk-restored" {
				t.Fatalf("recovered credential = %q", settings.APIKey)
			}
		})
	}
}

func stringPointer(value string) *string {
	return &value
}

func sealedAIModelCredential(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var sealed string
	err := pool.QueryRow(ctx, `
SELECT COALESCE(api_key_sealed, '')
FROM ai_model_settings WHERE singleton = true`).Scan(&sealed)
	return sealed, err
}

func replaceSealedAIModelCredential(
	ctx context.Context, pool *pgxpool.Pool, sealed string,
) error {
	_, err := pool.Exec(ctx, `
UPDATE ai_model_settings SET api_key_sealed = $1 WHERE singleton = true`, sealed)
	return err
}
