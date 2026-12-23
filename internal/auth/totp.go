package auth

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"html/template"
	"image/png"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/hotp"
	"github.com/pquerna/otp/totp"

	"github.com/OMG-Software/Atomiser/internal/web"
)

const totpPeriod = 30 // seconds

var secretEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// totpVerifier checks codes and remembers the last one each user signed in with,
// so a code that was overseen or intercepted cannot be replayed while it is still
// current. Memory is enough: a code outlives a restart by under two minutes.
type totpVerifier struct {
	mu   sync.Mutex
	used map[int64]uint64 // user id -> time step
}

// verifyOnce accepts each code of a user at most once.
func (v *totpVerifier) verifyOnce(userID int64, secret, code string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	step, ok := matchCode(secret, code, time.Now())
	if !ok || step <= v.used[userID] {
		return false
	}
	v.used[userID] = step
	return true
}

// matchCode returns the time step a code belongs to, allowing one step of clock
// drift either way. An empty secret matches nothing; HMAC would accept it.
func matchCode(secret, code string, now time.Time) (uint64, bool) {
	if secret == "" {
		return 0, false
	}
	current := uint64(now.Unix()) / totpPeriod
	for step := current - 1; step <= current+1; step++ {
		// An error means a malformed code or secret, which is simply no match.
		ok, _ := hotp.ValidateCustom(code, step, secret,
			hotp.ValidateOpts{Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if ok {
			return step, true
		}
	}
	return 0, false
}

// totpState reads the stored secret, creating one if the user has none.
func (s *Service) totpState(r *http.Request, userID int64) (secret string, enabled bool, err error) {
	// The condition keeps a second tab from replacing the secret the first one is
	// already showing.
	_, err = s.env.DB.ExecContext(r.Context(),
		"UPDATE users SET totp_secret = ? WHERE id = ? AND COALESCE(totp_secret, '') = '' AND totp_enabled = 0",
		newTOTPSecret(), userID)
	if err != nil {
		return "", false, err
	}
	var stored sql.NullString
	err = s.env.DB.QueryRowContext(r.Context(),
		"SELECT totp_secret, totp_enabled FROM users WHERE id = ?", userID).Scan(&stored, &enabled)
	return stored.String, enabled, err
}

func (s *Service) totpPage(w http.ResponseWriter, r *http.Request, user *web.User) error {
	secret, enabled, err := s.totpState(r, user.ID)
	if err != nil {
		return err
	}
	return s.renderTOTP(w, r, http.StatusOK, user, secret, enabled, "")
}

// renderTOTP shows the setup page. Once two-factor is enabled the secret is never
// shown again: whoever borrows a signed-in browser could otherwise copy it.
func (s *Service) renderTOTP(w http.ResponseWriter, r *http.Request, status int, user *web.User, secret string, enabled bool, message string) error {
	data := web.Data{"Enabled": enabled, "Error": message}
	if !enabled {
		qr, err := totpQR(cmp.Or(s.env.SiteTitle(r.Context()), "Atomiser"), user.Email, secret)
		if err != nil {
			return err
		}
		data["Secret"], data["QR"] = secret, qr
	}
	w.Header().Set("Cache-Control", "no-store")
	return s.env.Render(w, r, status, "auth/totp_setup.html", data)
}

func (s *Service) totpEnable(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	secret, enabled, err := s.totpState(r, user.ID)
	if err != nil {
		return err
	}
	if !enabled {
		if _, ok := matchCode(secret, r.PostFormValue("code"), time.Now()); !ok {
			return s.renderTOTP(w, r, http.StatusBadRequest, user, secret, false, "Invalid code. Please try again.")
		}
		changed, err := changedOne(r.Context(), s.env.DB,
			"UPDATE users SET totp_enabled = 1 WHERE id = ? AND totp_secret = ? AND totp_enabled = 0", user.ID, secret)
		if err != nil {
			return err
		}
		if changed {
			s.env.Audit(r, user.ID, "totp_enabled", "", "")
		}
	}
	web.Redirect(w, "/auth/totp/setup?success=1")
	return nil
}

func newTOTPSecret() string {
	secret := make([]byte, 20)
	rand.Read(secret) // never fails
	return secretEncoding.EncodeToString(secret)
}

// totpQR renders the enrolment QR code as a data URI.
func totpQR(issuer, account, secret string) (template.URL, error) {
	raw, err := secretEncoding.DecodeString(strings.TrimRight(strings.ToUpper(secret), "="))
	if err != nil {
		return "", fmt.Errorf("stored TOTP secret: %w", err)
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: issuer, AccountName: account, Secret: raw})
	if err != nil {
		return "", err
	}
	img, err := key.Image(400, 400) // shown at 200px, sharp on high-density screens
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", err
	}
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())), nil
}
