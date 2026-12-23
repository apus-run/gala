package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"time"

	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/pkg/jwtx"
	"gorm.io/gorm"
)

const (
	reviewSessionCookie = "__Host-review-session"
	reviewSessionTTL    = 30 * time.Minute
	materialLinkTTL     = 5 * time.Minute
)

var errReviewSession = errors.New("review session invalid")

// A login belongs to one case and its current material version. A new
// membership or a replacement version requires a new login to the case.
type reviewSession struct {
	TokenHash string         `gorm:"size:64;primaryKey"`
	Actor     approval.Actor `gorm:"embedded"`
	Version   string
	ExpiresAt time.Time
}

type reviewMaterialLink struct {
	TokenHash   string `gorm:"size:64;primaryKey"`
	SessionHash string
	TaskID      string
	ExpiresAt   time.Time
}

type reviewHTTP struct {
	app            *app
	files          fs.FS
	passwordHashes map[string]string
}

func newReviewHTTP(ctx context.Context, a *app, files fs.FS, passwordHashes map[string]string) (http.Handler, error) {
	if err := a.db.WithContext(ctx).AutoMigrate(&reviewSession{}, &reviewMaterialLink{}); err != nil {
		return nil, err
	}
	h := reviewHTTP{app: a, files: files, passwordHashes: maps.Clone(passwordHashes)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /session", h.login)
	mux.HandleFunc("GET /session", h.session)
	mux.HandleFunc("POST /logout", h.logout)
	mux.HandleFunc("POST /tasks/{taskID}/material-link", h.issueMaterialLink)
	mux.HandleFunc("GET /materials/{token}", h.downloadMaterial)
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		protected.ServeHTTP(w, r)
	}), nil
}

func (h reviewHTTP) login(w http.ResponseWriter, r *http.Request) {
	var credentials struct {
		Tenant   string
		User     string
		Password string
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || json.Unmarshal(body, &credentials) != nil {
		http.Error(w, "invalid login request", http.StatusBadRequest)
		return
	}
	hash, ok := h.passwordHashes[credentials.User]
	if !ok || jwtx.Compare(hash, credentials.Password) != nil {
		writeReviewHTTPError(w, errReviewSession)
		return
	}

	token := rand.Text()
	expires := time.Now().UTC().Add(reviewSessionTTL)
	err = gormstore.Transaction(r.Context(), h.app.db, func(_ context.Context, tx *gorm.DB) error {
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		var member membership
		err = tx.Where("tenant_id = ? AND user_id = ? AND active = ?", credentials.Tenant, credentials.User, true).
			Take(&member).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errReviewSession
		}
		if err != nil {
			return err
		}
		return tx.Create(&reviewSession{
			TokenHash: reviewTokenHash(token),
			Actor:     approval.Actor{TenantID: member.TenantID, MemberRef: member.MemberRef, UserID: member.UserID},
			Version:   current.Version,
			ExpiresAt: expires,
		}).Error
	})
	if err != nil {
		writeReviewHTTPError(w, err)
		return
	}
	setReviewCookie(w, token, int(reviewSessionTTL/time.Second))
	w.WriteHeader(http.StatusNoContent)
}

func (h reviewHTTP) session(w http.ResponseWriter, r *http.Request) {
	var actor approval.Actor
	err := h.withSession(r, func(_ *gorm.DB, session reviewSession) error {
		actor = session.Actor
		return nil
	})
	if err != nil {
		writeReviewHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(actor)
}

func (h reviewHTTP) logout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(reviewSessionCookie)
	if err != nil || cookie.Value == "" {
		writeReviewHTTPError(w, errReviewSession)
		return
	}
	err = gormstore.Transaction(r.Context(), h.app.db, func(_ context.Context, tx *gorm.DB) error {
		if _, err := lockedCase(tx); err != nil {
			return err
		}
		return tx.Where("token_hash = ?", reviewTokenHash(cookie.Value)).Delete(&reviewSession{}).Error
	})
	if err != nil {
		writeReviewHTTPError(w, err)
		return
	}
	setReviewCookie(w, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (h reviewHTTP) issueMaterialLink(w http.ResponseWriter, r *http.Request) {
	token := rand.Text()
	err := h.withSession(r, func(tx *gorm.DB, session reviewSession) error {
		taskID := r.PathValue("taskID")
		if _, err := materialGrant(tx, session.Actor, taskID); err != nil {
			return err
		}
		return tx.Create(&reviewMaterialLink{
			TokenHash:   reviewTokenHash(token),
			SessionHash: session.TokenHash,
			TaskID:      taskID,
			ExpiresAt:   time.Now().UTC().Add(materialLinkTTL),
		}).Error
	})
	if err != nil {
		writeReviewHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{"url": "/materials/" + token})
}

func (h reviewHTTP) downloadMaterial(w http.ResponseWriter, r *http.Request) {
	var contents []byte
	err := h.withSession(r, func(tx *gorm.DB, session reviewSession) error {
		var link reviewMaterialLink
		if err := tx.Where("token_hash = ? AND session_hash = ? AND expires_at > ?",
			reviewTokenHash(r.PathValue("token")), session.TokenHash, time.Now().UTC()).Take(&link).Error; err != nil {
			return err
		}
		access, err := materialGrant(tx, session.Actor, link.TaskID)
		if err != nil {
			return err
		}
		contents, err = fs.ReadFile(h.files, access.Resource)
		return err
	})
	if err != nil {
		writeReviewHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(contents)
}

func (h reviewHTTP) withSession(r *http.Request, fn func(*gorm.DB, reviewSession) error) error {
	cookie, err := r.Cookie(reviewSessionCookie)
	if err != nil || cookie.Value == "" {
		return errReviewSession
	}
	return gormstore.Transaction(r.Context(), h.app.db, func(_ context.Context, tx *gorm.DB) error {
		// Recheck the session, membership and grant under the same case lock
		// used by departure, logout and material replacement.
		current, err := lockedCase(tx)
		if err != nil {
			return err
		}
		var session reviewSession
		err = tx.Where("token_hash = ? AND version = ? AND expires_at > ?",
			reviewTokenHash(cookie.Value), current.Version, time.Now().UTC()).Take(&session).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errReviewSession
		}
		if err != nil {
			return err
		}
		if err := requireMembership(tx, session.Actor); err != nil {
			if errors.Is(err, approval.ErrForbidden) {
				return errReviewSession
			}
			return err
		}
		return fn(tx, session)
	})
}

func setReviewCookie(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: reviewSessionCookie, Value: token, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func reviewTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func writeReviewHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errReviewSession):
		http.Error(w, "review session required", http.StatusUnauthorized)
	case errors.Is(err, approval.ErrForbidden), errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, fs.ErrNotExist):
		http.Error(w, "material not found", http.StatusNotFound)
	default:
		http.Error(w, "review request failed", http.StatusInternalServerError)
	}
}
