package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const CookieName = "cloudlatch_session"

// HashPassword computes a salted iterated SHA-256 hash ("s256$<salt>$<hex>").
func HashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	return hashWithSalt(password, hex.EncodeToString(salt))
}

func hashWithSalt(password, saltHex string) string {
	h := sha256.Sum256([]byte(saltHex + ":" + password))
	for i := 0; i < 60000; i++ {
		h = sha256.Sum256(append(h[:], []byte(saltHex)...))
	}
	return fmt.Sprintf("s256$%s$%s", saltHex, hex.EncodeToString(h[:]))
}

func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 3 || parts[0] != "s256" {
		return false
	}
	expected := hashWithSalt(password, parts[1])
	return subtle.ConstantTimeCompare([]byte(expected), []byte(encoded)) == 1
}

type Manager struct {
	Mode   string // "standalone" or "proxy"
	Secret func() string
}

func (m *Manager) SignSession(user string, ttl time.Duration) string {
	exp := time.Now().Add(ttl).Unix()
	payload := fmt.Sprintf("%s|%d", user, exp)
	mac := hmac.New(sha256.New, []byte(m.Secret()))
	mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return payload + "|" + sig
}

func (m *Manager) VerifySession(token string) (string, bool) {
	parts := strings.Split(token, "|")
	if len(parts) != 3 {
		return "", false
	}
	user, expStr, sig := parts[0], parts[1], parts[2]
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return "", false
	}
	payload := user + "|" + expStr
	mac := hmac.New(sha256.New, []byte(m.Secret()))
	mac.Write([]byte(payload))
	expected := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(expected), []byte(sig)) != 1 {
		return "", false
	}
	return user, true
}

func (m *Manager) IsAuthenticated(r *http.Request) (string, bool) {
	if m.Mode == "proxy" {
		// Trusted reverse proxy (e.g. Homelab Portal Nginx auth_request)
		if u := strings.TrimSpace(r.Header.Get("X-Auth-User")); u != "" {
			return u, true
		}
		return "admin", true
	}
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	return m.VerifySession(c.Value)
}

func (m *Manager) SetSessionCookie(w http.ResponseWriter, r *http.Request, user string) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    m.SignSession(user, 7*24*time.Hour),
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   7 * 24 * 3600,
	})
}

func (m *Manager) ClearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
}
