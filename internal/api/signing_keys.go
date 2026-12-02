package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	v1 "github.com/supavise/supavise/internal/api/gen/v1"
	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/secrets"
)

// JWT signing keys (/v1/projects/{ref}/config/auth/signing-keys*), the calls behind Studio's
// Project settings, JWT keys page and the Management API of hosted Supabase. The model (the four
// states, which moves are allowed, what each service trusts) is internal/secrets/signingkeys.go and
// the work of applying a change (the registry, PostgREST, the Realtime and Storage tenants, GoTrue,
// a probe of each) is lifecycle.SigningKeyManager. This file is the HTTP shape: hosted's bodies and
// status codes, and the texts Studio shows or parses.
//
// A project is in one of two modes. In legacy mode (no key was ever stored) the list is empty and the
// legacy key answers 404, which is what makes Studio offer "Start using JWT signing keys"; in
// signing-keys mode the legacy JWT secret is one of the keys (HS256, public_jwk null) and the page
// lists every key. Hosted documents 200 and 201 for the success of these calls and 401, 403 and 429
// for their failure; the 400, 404 and 409 answers below are Supavise's choice, each with the reason
// in the message.
//
// Every call answers after the change is in force on every service (or after the previous keys were
// put back). A call on the same project waits for the one that runs.

const (
	signingKeyNotFound = "Signing key not found."
	// signingLegacyNotMigrated is hosted's text for the legacy key of a project that has not migrated.
	signingLegacyNotMigrated = "The legacy JWT secret has not been migrated to a signing key."
	// signingSecretMigrated is what Studio shows in place of a change of the legacy secret once the
	// project has signing keys (jwt-settings.tsx says the same).
	signingSecretMigrated = "Legacy JWT secret can only be changed by rotating to a standby key and then revoking it."
)

func (s *Server) routesSigningKeys(add func(string, handlerFunc)) {
	const base = "/v1/projects/{ref}/config/auth/signing-keys"
	add("GET "+base, s.listSigningKeys)
	add("POST "+base, s.createSigningKey)
	add("GET "+base+"/legacy", s.getLegacySigningKey)
	add("POST "+base+"/legacy", s.migrateLegacySigningKey)
	add("GET "+base+"/{id}", s.getSigningKey)
	add("PATCH "+base+"/{id}", s.updateSigningKey)
	add("DELETE "+base+"/{id}", s.deleteSigningKey)
}

// signingManager returns the manager's signing-key capability or a 501 for a server without it.
func (s *Server) signingManager() (lifecycle.SigningKeyManager, error) {
	m, ok := s.mgr.(lifecycle.SigningKeyManager)
	if !ok {
		return nil, errf(http.StatusNotImplemented, "This server cannot manage JWT signing keys")
	}
	return m, nil
}

// SigningKeyView is hosted's SigningKeyResponse of a record: the public half only. The legacy secret
// and an HS256 key have no public key (null), and nothing private is ever copied from the record.
func SigningKeyView(r secrets.SigningKeyRecord) v1.SigningKeyResponseOutput {
	var id openapi_types.UUID
	_ = id.UnmarshalText([]byte(r.ID))
	out := v1.SigningKeyResponseOutput{
		Id:        id,
		Algorithm: v1.SigningKeyResponseOutputAlgorithm(r.Algorithm),
		Status:    v1.SigningKeyResponseOutputStatus(r.Status),
		CreatedAt: r.CreatedAt.UTC(),
		UpdatedAt: r.UpdatedAt.UTC(),
	}
	if r.Algorithm != secrets.AlgHS256 && len(r.PublicJWK) > 0 {
		out.PublicJwk = json.RawMessage(r.PublicJWK)
	}
	return out
}

// signingKeyError turns a refusal or failure of a signing-keys call into the answer: the model's
// refusals keep their status and text, a throttled call carries the sentence Studio parses, and a
// failure while applying says whether the previous keys are back.
func (s *Server) signingKeyError(ref string, err error) error {
	var (
		throttled *lifecycle.SigningKeyThrottled
		conflict  *lifecycle.SigningKeyConflict
		invalid   *lifecycle.SigningKeyInvalid
		applying  *lifecycle.SigningKeysError
	)
	switch {
	case errors.Is(err, lifecycle.ErrSigningKeyNotFound):
		return errf(http.StatusNotFound, signingKeyNotFound)
	case errors.As(err, &throttled):
		// Hosted throttles a change to the keys for about five minutes; Studio reads the time out of the text.
		e := errf(http.StatusTooManyRequests, "%s", throttled.Error())
		wait := time.Until(throttled.Until)
		if wait < time.Second {
			wait = time.Second
		}
		e.Header = http.Header{"Retry-After": []string{strconv.Itoa(int(wait.Round(time.Second) / time.Second))}}
		return e
	case errors.As(err, &conflict):
		return errf(http.StatusConflict, "%s", conflict.Msg)
	case errors.As(err, &invalid):
		return errf(http.StatusBadRequest, "%s", invalid.Msg)
	case errors.Is(err, lifecycle.ErrInvalidState):
		return errf(http.StatusConflict, "%v", err)
	case errors.As(err, &applying):
		s.log.Error("signing keys change failed", "ref", ref, "step", applying.Step, "previous_keys_restored", !applying.NotRestored, "err", applying.Err)
		if applying.NotRestored {
			return errf(http.StatusInternalServerError, "Failed to apply the change to the signing keys, and the previous keys could not be restored; check the project's services (supavise projects health %s) and the supavise journal", ref)
		}
		return errf(http.StatusInternalServerError, "Failed to apply the change to the signing keys; the previous keys are back in use")
	}
	s.log.Error("signing keys call failed", "ref", ref, "err", err)
	return errf(http.StatusInternalServerError, "Failed to change the signing keys")
}

// signingKeysApplied finishes a call that changed the keys. The Edge Functions read the key set from
// their environment, so they are told now (a failure is logged and the reconcile repeats it). A read
// replica that could not follow leaves the change in force, so the answer says which one; nil
// otherwise.
func (s *Server) signingKeysApplied(r *http.Request, ref string, err error) error {
	var replicaErr *lifecycle.ReplicaKeysError
	if err != nil && !errors.As(err, &replicaErr) {
		return s.signingKeyError(ref, err)
	}
	ctx, cancel := detached(r, applyTimeout)
	defer cancel()
	s.functionsGone(ctx, ref)
	if replicaErr != nil {
		s.log.Error("signing keys changed, but read replicas still trust the previous keys", "ref", ref, "err", replicaErr)
		return errf(http.StatusInternalServerError, "%s", replicaSigningKeysMessage(replicaErr))
	}
	return nil
}

// replicaSigningKeysMessage is the answer to a change of the signing keys that left read replicas on the
// previous ones. The change stays in force: taking it back would trust a revoked key again.
func replicaSigningKeysMessage(e *lifecycle.ReplicaKeysError) string {
	const fix = "Restart each from Database, Read Replicas to bring it up to date. Until then it still trusts the previous signing keys."
	if len(e.Failed) == 0 {
		return "The signing keys were changed, but the project's read replicas could not be listed, so they may still trust the previous keys. Restart them from Database, Read Replicas."
	}
	ids := make([]string, len(e.Failed))
	for i, f := range e.Failed {
		ids[i] = f.Identifier
	}
	if len(ids) == 1 {
		return "The signing keys were changed, but the read replica " + ids[0] + " could not be updated. " + fix
	}
	return "The signing keys were changed, but these read replicas could not be updated: " + strings.Join(ids, ", ") + ". " + fix
}

// listSigningKeys answers every key in every state; a project that has not migrated has none.
func (s *Server) listSigningKeys(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	set, err := m.SigningKeys(r.Context(), p.Ref)
	if err != nil {
		return s.signingKeyError(p.Ref, err)
	}
	keys := []v1.SigningKeyResponseOutput{}
	for _, rec := range set.Records() {
		keys = append(keys, SigningKeyView(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
	return nil
}

// getSigningKey answers one key.
func (s *Server) getSigningKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	set, err := m.SigningKeys(r.Context(), p.Ref)
	if err != nil {
		return s.signingKeyError(p.Ref, err)
	}
	rec, ok := set.Record(strings.ToLower(r.PathValue("id")))
	if !ok {
		return errf(http.StatusNotFound, signingKeyNotFound)
	}
	writeJSON(w, http.StatusOK, SigningKeyView(rec))
	return nil
}

// getLegacySigningKey answers the key that stands for the legacy JWT secret, or 404 while the project has
// not migrated it. Studio reads the 404 as "no legacy key": it offers to start using signing keys, and
// until then to change the legacy secret.
func (s *Server) getLegacySigningKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	set, err := m.SigningKeys(r.Context(), p.Ref)
	if err != nil {
		return s.signingKeyError(p.Ref, err)
	}
	legacy := set.Legacy()
	if legacy == nil {
		return errf(http.StatusNotFound, signingLegacyNotMigrated)
	}
	writeJSON(w, http.StatusOK, SigningKeyView(*legacy))
	return nil
}

// migrateLegacySigningKey is Studio's "Migrate JWT secret": the project's secret becomes a key in use and a
// new asymmetric key waits on standby. No token changes. It answers with the legacy key, as hosted does.
func (s *Server) migrateLegacySigningKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	done, err := s.beginOp()
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := detached(r, applyTimeout)
	defer cancel()
	rec, err := m.MigrateLegacy(ctx, p.Ref)
	if err := s.signingKeysApplied(r, p.Ref, err); err != nil {
		return err
	}
	s.log.Info("legacy JWT secret migrated to a signing key", "ref", p.Ref, "key", rec.ID)
	writeJSON(w, http.StatusCreated, SigningKeyView(rec))
	return nil
}

// createSigningKey adds a key: generated, or imported when the body carries a private_jwk. It is created on
// standby unless the body says in_use, which creates it and rotates to it in one step.
func (s *Server) createSigningKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	var in v1.CreateSigningKeyBody
	if err := decode(r, &in); err != nil {
		return err
	}
	if !in.Algorithm.Valid() {
		return errf(http.StatusBadRequest, "algorithm must be one of EdDSA, ES256, RS256 or HS256")
	}
	req := lifecycle.CreateSigningKey{Algorithm: string(in.Algorithm)}
	if in.Status != nil {
		switch st := secrets.SigningStatus(*in.Status); st {
		case secrets.SigningInUse, secrets.SigningStandby:
			req.Status = st
		default:
			return errf(http.StatusBadRequest, "status must be in_use or standby")
		}
	}
	if in.PrivateJwk != nil {
		raw, err := in.PrivateJwk.MarshalJSON()
		if err != nil || len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
			return errf(http.StatusBadRequest, "private_jwk is not a JSON object")
		}
		req.PrivateJWK = raw
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	done, err := s.beginOp()
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := detached(r, applyTimeout)
	defer cancel()
	rec, err := m.CreateSigningKey(ctx, p.Ref, req)
	if err := s.signingKeysApplied(r, p.Ref, err); err != nil {
		return err
	}
	s.log.Info("signing key created", "ref", p.Ref, "key", rec.ID, "algorithm", rec.Algorithm, "status", rec.Status)
	writeJSON(w, http.StatusCreated, SigningKeyView(rec))
	return nil
}

// updateSigningKey moves a key to another state. The body is {status} and nothing else (hosted's schema
// has no other member). Moving a standby key to in_use is the rotation.
func (s *Server) updateSigningKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	var in v1.UpdateSigningKeyBody
	if err := decodeStrict(r, &in); err != nil {
		return err
	}
	to := secrets.SigningStatus(in.Status)
	if !to.Valid() {
		return errf(http.StatusBadRequest, "status must be one of in_use, standby, previously_used or revoked")
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	done, err := s.beginOp()
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := detached(r, applyTimeout)
	defer cancel()
	rec, err := m.SetSigningKeyStatus(ctx, p.Ref, strings.ToLower(r.PathValue("id")), to)
	if err := s.signingKeysApplied(r, p.Ref, err); err != nil {
		return err
	}
	s.log.Info("signing key moved", "ref", p.Ref, "key", rec.ID, "status", rec.Status)
	writeJSON(w, http.StatusOK, SigningKeyView(rec))
	return nil
}

// deleteSigningKey removes a revoked key for good, private half and all. It answers with the key as it was.
func (s *Server) deleteSigningKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	m, err := s.signingManager()
	if err != nil {
		return err
	}
	done, err := s.beginOp()
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := detached(r, applyTimeout)
	defer cancel()
	rec, err := m.DeleteSigningKey(ctx, p.Ref, strings.ToLower(r.PathValue("id")))
	if err := s.signingKeysApplied(r, p.Ref, err); err != nil {
		return err
	}
	s.log.Info("signing key deleted", "ref", p.Ref, "key", rec.ID)
	writeJSON(w, http.StatusOK, SigningKeyView(rec))
	return nil
}
