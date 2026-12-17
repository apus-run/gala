package webhooks

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

// Signer supplies a complete v2a webhook-signature header. Implementations
// must be local, prompt and concurrency-safe. For remote keys use SignDigest.
type Signer interface {
	Sign(endpointID, msgID string, ts time.Time, payload []byte) (string, error)
}

const secretPrefix = "whsec_"

// GenerateSecret returns a fresh Standard Webhooks v1 signing secret.
func GenerateSecret() string {
	var key [32]byte
	rand.Read(key[:])
	return secretPrefix + base64.StdEncoding.EncodeToString(key[:])
}

// ValidateSecret checks the same format and size limits as the sender.
func ValidateSecret(secret string) error {
	key, err := decodeSecret(secret)
	clear(key)
	return err
}

var errInvalidSecret = errors.New("webhooks: invalid whsec_ key, expected base64 of 24..64 bytes")

func decodeSecret(secret string) ([]byte, error) {
	raw, ok := strings.CutPrefix(secret, secretPrefix)
	if !ok || len(raw) > 88 || strings.ContainsAny(raw, "\r\n") {
		return nil, errInvalidSecret
	}
	key, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil || len(key) < 24 || len(key) > 64 {
		clear(key)
		return nil, errInvalidSecret
	}
	return key, nil
}

func (s *HTTPSender) signature(ctx context.Context, d *Delivery, ts string, now time.Time) string {
	switch d.Endpoint.Scheme {
	case SchemeV1:
		prefix := d.Event.ID + "." + ts + "."
		var signatures []string
		for _, secret := range d.Endpoint.Secrets {
			if !secret.ExpiresAt.IsZero() && !secret.ExpiresAt.After(now) {
				continue
			}
			key, err := decodeSecret(secret.Value())
			if err != nil {
				return ""
			}
			mac := hmac.New(sha256.New, key)
			clear(key)
			mac.Write([]byte(prefix))
			mac.Write(d.Event.Payload)
			signatures = append(signatures, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		}
		return strings.Join(signatures, " ")
	case SchemeV2a:
		if d.Endpoint.ID == "" || strings.Contains(d.Endpoint.ID, ".") {
			return ""
		}
		if s.asymmetric != nil {
			header, err := s.asymmetric.Sign(d.Endpoint.ID, d.Event.ID, now, d.Event.Payload)
			if err != nil {
				return ""
			}
			raw, ok := strings.CutPrefix(header, "v2a,")
			if !ok || len(raw) != base64.StdEncoding.EncodedLen(ed25519.SignatureSize) {
				return ""
			}
			sig, err := base64.StdEncoding.Strict().DecodeString(raw)
			if err != nil || len(sig) != ed25519.SignatureSize {
				return ""
			}
			return header
		}
		if s.signDigest == nil {
			return ""
		}
		hash, err := standard.AsymmetricSignedContentHash(d.Endpoint.ID, d.Event.ID, now, d.Event.Payload)
		if err != nil {
			return ""
		}
		sig, err := s.signDigest(ctx, [sha256.Size]byte(hash))
		if err != nil {
			return ""
		}
		header, _ := standard.FormatAsymmetricSignature(sig)
		return header
	}
	return ""
}
