package worker

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
)

type taskAuthorization struct {
	lead       string
	signingKey string
}

type workerIdentityKey struct{}

// Credentials are separated by task and Worker. The mailbox carries only a
// signature for this operation, so reading a request cannot sign another one.
func (a taskAuthorization) workerCredential(actorID string) string {
	return actorID + "." + signRecord(a.signingKey, actorID)
}

func recordContext(credential string, req Request) string {
	if req.Op != recordOp {
		if strings.HasPrefix(credential, "w-") {
			return ""
		}
		return credential
	}
	actorID, key, ok := strings.Cut(credential, ".")
	if !ok {
		return ""
	}
	return actorID + "." + signRecord(key, req.RequestID+"\x00"+hashRequest(req))
}

func signRecord(key, value string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a taskAuthorization) authenticate(ctx context.Context, env requestEnvelope, id string) (context.Context, bool) {
	if env.Request.Op != recordOp {
		return ctx, a.lead != "" && subtle.ConstantTimeCompare([]byte(env.Context), []byte(a.lead)) == 1
	}
	actorID, signature, ok := strings.Cut(env.Context, ".")
	if a.signingKey == "" || !ok || !strings.HasPrefix(actorID, "w-") || !isRequestID(strings.TrimPrefix(actorID, "w-")) ||
		!isRequestID(id) || id != env.Request.RequestID {
		return ctx, false
	}
	key := signRecord(a.signingKey, actorID)
	expected := signRecord(key, id+"\x00"+hashRequest(env.Request))
	if !hmac.Equal([]byte(signature), []byte(expected)) {
		return ctx, false
	}
	return context.WithValue(ctx, workerIdentityKey{}, actorID), true
}
