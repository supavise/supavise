package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/secrets"
)

// fakeSigningConfig is what a test sets on fakeManager to shape the signing-keys calls: the cooldown and
// the delete delay of [auth], and the failures an apply can end in.
type fakeSigningConfig struct {
	cooldown, deleteDelay time.Duration
	// applyErr is returned by a change after nothing changed (the apply failed and the previous keys are back).
	applyErr error
	// replicas, when set, is returned together with the new key: the change is in force and a replica did not follow.
	replicas *lifecycle.ReplicaKeysError
	// calls is "op ref" for every call that reached the manager.
	calls []string
}

var _ lifecycle.SigningKeyManager = (*fakeManager)(nil)

func (m *fakeManager) SigningKeys(_ context.Context, ref string) (*secrets.SigningSet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sign.calls = append(m.sign.calls, "list "+ref)
	if _, ok := m.keys[ref]; !ok {
		return nil, errors.New("no keys")
	}
	return m.signing[ref], nil
}

// change is the engine's common path in miniature: the model decides, the fake stores.
func (m *fakeManager) changeSigning(ctx context.Context, op, ref string, throttled bool, build func(set *secrets.SigningSet, o secrets.TransitionOpts) (*secrets.SigningPlan, error)) (secrets.SigningKeyRecord, error) {
	k, err := m.Keys(ctx, ref)
	if err != nil {
		return secrets.SigningKeyRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sign.calls = append(m.sign.calls, op+" "+ref)
	old := m.signing[ref]
	now := time.Now()
	if throttled {
		if until := old.CooldownUntil(now, m.sign.cooldown); !until.IsZero() {
			return secrets.SigningKeyRecord{}, &lifecycle.SigningKeyThrottled{Until: until}
		}
	}
	plan, err := build(old, secrets.TransitionOpts{Now: now, LegacyDisabled: k.LegacyDisabled, DeleteDelay: m.sign.deleteDelay})
	if err != nil {
		var se *secrets.SigningError
		if errors.As(err, &se) {
			switch se.Kind {
			case secrets.SigningNotFound:
				return secrets.SigningKeyRecord{}, lifecycle.ErrSigningKeyNotFound
			case secrets.SigningConflict:
				return secrets.SigningKeyRecord{}, &lifecycle.SigningKeyConflict{Msg: se.Msg}
			}
			return secrets.SigningKeyRecord{}, &lifecycle.SigningKeyInvalid{Msg: se.Msg}
		}
		return secrets.SigningKeyRecord{}, err
	}
	if plan.NoChange() {
		return plan.Key, nil
	}
	if m.sign.applyErr != nil {
		return secrets.SigningKeyRecord{}, &lifecycle.SigningKeysError{Step: lifecycle.KeyStepProbe, Err: m.sign.applyErr}
	}
	m.signing[ref] = plan.Set
	if m.sign.replicas != nil && plan.Kind != secrets.PlanDeleted {
		return plan.Key, m.sign.replicas
	}
	return plan.Key, nil
}

func (m *fakeManager) MigrateLegacy(ctx context.Context, ref string) (secrets.SigningKeyRecord, error) {
	return m.changeSigning(ctx, "migrate", ref, false, func(old *secrets.SigningSet, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		if old.Migrated() {
			return nil, &secrets.SigningError{Kind: secrets.SigningConflict, Msg: "The legacy JWT secret is already a signing key."}
		}
		return secrets.MigrateLegacy(ref, secrets.AlgES256, o.Now)
	})
}

func (m *fakeManager) CreateSigningKey(ctx context.Context, ref string, in lifecycle.CreateSigningKey) (secrets.SigningKeyRecord, error) {
	return m.changeSigning(ctx, "create", ref, true, func(old *secrets.SigningSet, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		status := in.Status
		if status == "" {
			status = secrets.SigningStandby
		}
		var key secrets.SigningKeyRecord
		var err error
		if len(in.PrivateJWK) > 0 {
			key, err = secrets.ImportSigningKey(ref, in.Algorithm, in.PrivateJWK, old, o.Now)
		} else {
			key, err = secrets.GenerateSigningKey(ref, in.Algorithm, o.Now)
		}
		if err != nil {
			return nil, err
		}
		return old.Create(key, status, o)
	})
}

func (m *fakeManager) SetSigningKeyStatus(ctx context.Context, ref, id string, to secrets.SigningStatus) (secrets.SigningKeyRecord, error) {
	return m.changeSigning(ctx, "status "+id+" "+string(to), ref, true, func(old *secrets.SigningSet, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		return old.Transition(id, to, o)
	})
}

func (m *fakeManager) DeleteSigningKey(ctx context.Context, ref, id string) (secrets.SigningKeyRecord, error) {
	return m.changeSigning(ctx, "delete "+id, ref, true, func(old *secrets.SigningSet, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		return old.Delete(id, o)
	})
}

func (m *fakeManager) AddTrustedSigningKey(ctx context.Context, ref string, publicJWK json.RawMessage) (secrets.SigningKeyRecord, error) {
	return m.changeSigning(ctx, "trust", ref, true, func(old *secrets.SigningSet, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		key, err := secrets.ImportPublicKey(ref, publicJWK, old, o.Now)
		if err != nil {
			return nil, err
		}
		return old.CreatePublic(key, o)
	})
}

// migrate puts a project's keys in signing-keys mode the way the daemon does at start, for tests that begin there.
func (m *fakeManager) migrate(ref string) error {
	_, err := m.MigrateLegacy(context.Background(), ref)
	if err != nil {
		return fmt.Errorf("migrate %s: %w", ref, err)
	}
	return nil
}
