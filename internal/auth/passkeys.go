package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const challengeTTL = 5 * time.Minute

// errPasskeyLogin is the only reason /auth/passkey/login gives for a refusal.
// Telling "no such challenge" from "wrong signature" would reveal which accounts
// have passkeys, because decoy challenges are never stored.
var errPasskeyLogin = web.BadRequest("Passkey sign-in failed or timed out. Please try again.")

func newWebAuthn(cfg *config.Config, log *slog.Logger) (*webauthn.WebAuthn, error) {
	rpID := cfg.WebAuthnRPID
	if err := protocol.ValidateRPID(rpID); err != nil {
		return nil, fmt.Errorf("WEBAUTHN_RP_ID must be a bare domain name such as videos.example.com, got %q: %w", rpID, err)
	}
	origins := []string{"https://" + rpID}
	if rpID == "localhost" {
		origins = append(origins, fmt.Sprintf("http://localhost:%d", cfg.Port))
	}
	if cfg.SiteURL == "" && rpID != "localhost" {
		log.Warn("SITE_URL is not set, so passkeys work only on the WEBAUTHN_RP_ID domain itself, not on a subdomain", "rp_id", rpID)
	}
	if site, err := url.Parse(strings.ToLower(cfg.SiteURL)); err == nil && site.Host != "" {
		origins = append(origins, site.Scheme+"://"+site.Host)
		if host := site.Hostname(); host != rpID && !strings.HasSuffix(host, "."+rpID) {
			log.Warn("passkeys will not work: SITE_URL is not on the WEBAUTHN_RP_ID domain",
				"site_url", cfg.SiteURL, "rp_id", rpID)
		}
	}
	timeout := webauthn.TimeoutConfig{Enforce: true, Timeout: challengeTTL}
	return webauthn.New(&webauthn.Config{
		RPID: rpID, RPDisplayName: "Atomiser", RPOrigins: origins,
		// Verification makes a passkey two factors, which is why signing in with
		// one does not ask for a TOTP code as well.
		AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired},
		Timeouts:               webauthn.TimeoutsConfig{Login: timeout, Registration: timeout},
	})
}

// passkeyUser implements webauthn.User. The user handle is the decimal user id.
type passkeyUser struct {
	id          int64
	name        string
	displayName string
	credentials []webauthn.Credential
}

func (u *passkeyUser) WebAuthnID() []byte                         { return strconv.AppendInt(nil, u.id, 10) }
func (u *passkeyUser) WebAuthnName() string                       { return u.name }
func (u *passkeyUser) WebAuthnDisplayName() string                { return u.displayName }
func (u *passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

// credentials returns a user's passkeys. public_key holds the COSE encoding.
func credentials(ctx context.Context, q db.Querier, userID int64) ([]webauthn.Credential, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT credential_id, public_key, sign_count FROM webauthn_credentials WHERE user_id = ? ORDER BY id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []webauthn.Credential
	for rows.Next() {
		var c webauthn.Credential
		if err := rows.Scan(&c.ID, &c.PublicKey, &c.Authenticator.SignCount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type passkeyRow struct {
	ID         int64
	Transports string
}

func (s *Service) passkeysPage(w http.ResponseWriter, r *http.Request, user *web.User) error {
	rows, err := s.env.DB.QueryContext(r.Context(),
		"SELECT id, COALESCE(transports, '') FROM webauthn_credentials WHERE user_id = ? ORDER BY id", user.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var passkeys []passkeyRow
	for rows.Next() {
		var p passkeyRow
		if err := rows.Scan(&p.ID, &p.Transports); err != nil {
			return err
		}
		passkeys = append(passkeys, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return s.env.Render(w, r, http.StatusOK, "auth/passkeys.html", web.Data{"Credentials": passkeys})
}

func (s *Service) passkeyDelete(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	id := r.PathValue("id")
	removed, err := changedOne(r.Context(), s.env.DB,
		"DELETE FROM webauthn_credentials WHERE id = ? AND user_id = ?", id, user.ID)
	if err != nil {
		return err
	}
	if !removed {
		return web.NotFound("Passkey not found")
	}
	s.env.Audit(r, user.ID, "passkey_removed", "passkey", id)
	web.Redirect(w, "/auth/passkeys?success=1")
	return nil
}

func (s *Service) passkeyRegisterOptions(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := readJSON(w, r, &struct{}{}); err != nil {
		return err
	}
	existing, err := credentials(r.Context(), s.env.DB, user.ID)
	if err != nil {
		return err
	}
	options, session, err := s.webauthn.BeginRegistration(
		&passkeyUser{id: user.ID, name: user.Email, displayName: user.Name()},
		webauthn.WithExclusions(webauthn.Credentials(existing).CredentialDescriptors()))
	if err != nil {
		return err
	}
	state, err := json.Marshal(session)
	if err != nil {
		return err
	}
	_, err = s.env.DB.ExecContext(r.Context(),
		"UPDATE sessions SET webauthn_challenge = ?, webauthn_state = ? WHERE id = ?",
		session.Challenge, string(state), user.SessionID)
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, options)
}

func (s *Service) passkeyRegister(w http.ResponseWriter, r *http.Request, user *web.User) error {
	var body protocol.CredentialCreationResponse
	if err := readJSON(w, r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	session, err := s.takeRegistration(ctx, user.SessionID)
	if err != nil {
		return err
	}
	parsed, err := body.Parse()
	if err != nil {
		return web.BadRequest("Invalid WebAuthn response: " + err.Error())
	}
	credential, err := s.webauthn.CreateCredential(&passkeyUser{id: user.ID}, *session, parsed)
	if err != nil {
		return web.BadRequest("Invalid WebAuthn response: " + err.Error())
	}
	added, err := changedOne(ctx, s.env.DB, `
		INSERT INTO webauthn_credentials (credential_id, user_id, public_key, sign_count, transports)
		VALUES (?, ?, ?, ?, NULLIF(?, '')) ON CONFLICT (credential_id) DO NOTHING`,
		credential.ID, user.ID, credential.PublicKey, credential.Authenticator.SignCount,
		joinTransports(credential.Transport))
	if err != nil {
		return err
	}
	if !added {
		return web.BadRequest("This passkey is already registered")
	}
	s.env.Audit(r, user.ID, "passkey_registered", "", "")
	return writeSuccess(w)
}

// takeRegistration returns the session's pending registration and clears it, so
// each challenge can be answered once.
func (s *Service) takeRegistration(ctx context.Context, sessionID int64) (*webauthn.SessionData, error) {
	none := web.BadRequest("No pending passkey registration")
	var state sql.NullString
	err := s.env.DB.QueryRowContext(ctx, "SELECT webauthn_state FROM sessions WHERE id = ?", sessionID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !state.Valid) {
		return nil, none
	}
	if err != nil {
		return nil, err
	}
	taken, err := changedOne(ctx, s.env.DB, `
		UPDATE sessions SET webauthn_challenge = NULL, webauthn_state = NULL
		WHERE id = ? AND webauthn_state = ?`, sessionID, state.String)
	if err != nil {
		return nil, err
	}
	var session webauthn.SessionData
	if !taken || json.Unmarshal([]byte(state.String), &session) != nil {
		return nil, none
	}
	return &session, nil
}

// joinTransports keeps the transports defined by the WebAuthn specification.
func joinTransports(transports []protocol.AuthenticatorTransport) string {
	known := []protocol.AuthenticatorTransport{
		protocol.USB, protocol.NFC, protocol.BLE, protocol.SmartCard, protocol.Hybrid, protocol.Internal,
	}
	var out []string
	for _, t := range known {
		if slices.Contains(transports, t) {
			out = append(out, string(t))
		}
	}
	return strings.Join(out, ",")
}

// pendingLogin is stored with a login challenge.
type pendingLogin struct {
	Session webauthn.SessionData
	Attempt ratelimit.Attempt
}

func (s *Service) passkeyLoginOptions(w http.ResponseWriter, r *http.Request) error {
	var body struct{ Email string }
	if err := readJSON(w, r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	email := ratelimit.NormalizeEmail(body.Email)
	if email == "" {
		return web.BadRequest("Email required")
	}
	token := security.NewToken()
	var options *protocol.CredentialAssertion
	// Every request stays counted until its sign-in succeeds.
	_, wait, err := s.limiter.BeginWith(ctx, ratelimit.Passkey, email, web.ClientIP(r), func(tx *sql.Tx, attempt ratelimit.Attempt) error {
		user := &passkeyUser{}
		account, err := accountByEmail(ctx, tx, email)
		if err != nil {
			return err
		}
		if account != nil {
			user.id = account.id
			if user.credentials, err = credentials(ctx, tx, account.id); err != nil {
				return err
			}
		}
		// An unknown address, or an account without passkeys, gets a made-up
		// credential, so that the answer looks the same for everybody.
		real := len(user.credentials) > 0
		if !real {
			user.credentials = []webauthn.Credential{{ID: s.decoyCredentialID(email)}}
		}
		var session *webauthn.SessionData
		if options, session, err = s.webauthn.BeginLogin(user); err != nil {
			return err
		}
		return storeChallenge(ctx, tx, token, user.id, real, pendingLogin{*session, attempt})
	})
	if err != nil {
		return err
	}
	if wait > 0 {
		return web.Error(http.StatusTooManyRequests, ratelimit.Message(wait))
	}
	return web.JSON(w, http.StatusOK, map[string]any{"options": options, "temp_token": token})
}

// storeChallenge saves a pending login, unless it is a decoy, and drops expired
// ones.
//
// The row's purpose must stay 'webauthn'. Anyone can obtain its token by naming an
// email address, so web.CurrentUser must never take it for a login session.
func storeChallenge(ctx context.Context, tx *sql.Tx, token string, userID int64, real bool, login pendingLogin) error {
	state, err := json.Marshal(login)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE purpose = 'webauthn' AND expires_at < ?", db.Now())
	if err != nil || !real {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (token_hash, user_id, expires_at, purpose, webauthn_challenge, webauthn_state)
		VALUES (?, ?, ?, 'webauthn', ?, ?)`,
		security.HashToken(token), userID, db.Stamp(time.Now().Add(challengeTTL)),
		login.Session.Challenge, string(state))
	return err
}

// decoyCredentialID derives a plausible credential id for an address. It is keyed,
// so nobody can compute it and compare, and deterministic, so asking twice does
// not give it away. Without a SECRET_KEY the key lasts only as long as the process.
func (s *Service) decoyCredentialID(email string) []byte {
	mac := hmac.New(sha512.New, s.decoyKey)
	mac.Write([]byte(email))
	sum := mac.Sum(nil)
	lengths := []int{16, 20, 32} // as issued by Google, Apple and Windows
	return sum[:lengths[int(sum[63])%len(lengths)]]
}

func (s *Service) passkeyLogin(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		TempToken string `json:"temp_token"`
		protocol.CredentialAssertionResponse
	}
	if err := readJSON(w, r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	parsed, err := body.Parse()
	if err != nil {
		return errPasskeyLogin
	}
	userID, login, err := s.takeChallenge(ctx, body.TempToken)
	if err != nil {
		return err
	}
	// Only the passkeys of the user the challenge was issued for are candidates.
	user := &passkeyUser{id: userID}
	if user.credentials, err = credentials(ctx, s.env.DB, userID); err != nil {
		return err
	}
	for i := range user.credentials {
		// The library insists that the backup-eligible flag matches the one seen at
		// registration, which the schema has no column for. Synced passkeys set it
		// and hardware keys do not. It is covered by the signature and nothing here
		// depends on it, so take the authenticator's word.
		user.credentials[i].Flags.BackupEligible = parsed.Response.AuthenticatorData.Flags.HasBackupEligible()
	}
	credential, err := s.webauthn.ValidateLogin(user, login.Session, parsed)
	if err != nil {
		s.env.Log.Info("passkey login refused", "user_id", userID, "error", err)
		return errPasskeyLogin
	}
	if credential.Authenticator.CloneWarning {
		// A counter that did not advance means two copies of the key exist. Synced
		// passkeys always report zero, which does not count as a warning.
		s.env.Log.Warn("passkey login refused: signature counter did not advance, the key may be cloned", "user_id", userID)
		return errPasskeyLogin
	}

	// The counter condition catches two copies of a key signing in at once.
	var email string
	err = s.env.DB.QueryRowContext(ctx, `
		UPDATE webauthn_credentials SET sign_count = ?
		WHERE credential_id = ? AND user_id = ? AND (sign_count < ? OR sign_count = 0)
		RETURNING (SELECT email FROM users WHERE id = user_id)`,
		credential.Authenticator.SignCount, credential.ID, userID, credential.Authenticator.SignCount).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return errPasskeyLogin // or removed in the meantime
	}
	if err != nil {
		return err
	}
	if err := s.signIn(w, r, userID, email, login.Attempt); err != nil {
		return err
	}
	s.env.Audit(r, userID, "login_passkey", "", "")
	return writeSuccess(w)
}

// takeChallenge consumes a login challenge, so each can be answered once.
func (s *Service) takeChallenge(ctx context.Context, token string) (int64, *pendingLogin, error) {
	var userID int64
	var expires db.Time
	var state string
	err := s.env.DB.QueryRowContext(ctx, `
		DELETE FROM sessions WHERE token_hash = ? AND purpose = 'webauthn'
		RETURNING user_id, expires_at, COALESCE(webauthn_state, '')`, security.HashToken(token)).
		Scan(&userID, &expires, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errPasskeyLogin
	}
	if err != nil {
		return 0, nil, err
	}
	var login pendingLogin
	if expires.Before(time.Now()) || json.Unmarshal([]byte(state), &login) != nil {
		return 0, nil, errPasskeyLogin
	}
	return userID, &login, nil
}
