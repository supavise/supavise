package lifecycle

import (
	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/secrets"
)

// SigningChoice is the CreateRequest.Signing that gives a new project the same shape of signing keys as the
// project whose keys are k: es256 or rs256 when an asymmetric key is in use there, legacy when the project
// signs with its JWT secret (it never migrated, or it migrated and has not rotated yet). A branch and a
// restore into a new project use it, because the keys of a project are its own: private keys are never
// copied, so the new project gets a key of its own of the same algorithm and the JWT secret it is given
// stays trusted for its anon and service_role keys.
func SigningChoice(k *secrets.ProjectKeys) string {
	if k == nil {
		return config.SigningKeysLegacy
	}
	if r := k.Signing.InUse(); r != nil {
		switch r.Algorithm {
		case secrets.AlgES256:
			return config.SigningKeysES256
		case secrets.AlgRS256:
			return config.SigningKeysRS256
		}
	}
	return config.SigningKeysLegacy
}
