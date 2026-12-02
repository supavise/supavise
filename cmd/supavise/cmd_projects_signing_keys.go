package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/supavise/supavise/internal/api"
	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/secrets"
)

// `supavise projects signing-keys` is the node-local path to the keys that sign a project's tokens, the
// same work the dashboard's JWT Keys page and the Management API do (internal/api/signing_keys.go): the
// commands call lifecycle.Engine directly, like `projects rotate-keys`. A remote node is reached through
// the Management API instead. Private keys are never printed: a generated key cannot be read back, and
// a key given with --private-jwk-file stays in the registry.

// rotateWarning is what a rotation changes for code outside the project. The dashboard's rotate dialog
// says the same.
const rotateWarning = "Tokens issued before the rotation stay valid until they expire, and sessions keep working.\n" +
	"New access tokens are signed with the new key: code that verifies user tokens with the shared JWT secret (your own\n" +
	"backend, a gateway, a function that calls jose.jwtVerify with the secret) stops accepting them. Point it at\n" +
	"https://<ref>.<domain>/auth/v1/.well-known/jwks.json first."

// signingKeyArgs are the flags of the signing-keys commands.
var (
	skJSON        bool
	skAlg         string
	skInUse       bool
	skPrivateFile string
	skAll         bool
	skKeyID       string
	skJWKSFile    string
)

type skCommand func(cmd *cobra.Command, n *lifecycle.Node, ref string, args []string) (secrets.SigningKeyRecord, string, error)

// signingKeysCmd is a command that changes one key: fn does it on the node, and the key is printed as JSON
// or the text in words.
func signingKeysCmd(use, short string, args cobra.PositionalArgs, fn skCommand) *cobra.Command {
	return projectCmd(use, short, args, func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
		rec, say, err := fn(cmd, n, a[0], a[1:])
		// A read replica that could not follow leaves the change in force: print the key first, name the replicas after.
		var replicaErr *lifecycle.ReplicaKeysError
		if errors.As(err, &replicaErr) && rec.ID != "" {
			err = nil
		} else {
			replicaErr = nil
		}
		if err != nil {
			return err
		}
		// The Edge Functions read the key set from their environment: write it now instead of at the next reconcile.
		if n.Cfg.Functions.Enabled {
			if err := syncFunctions(cmd.Context(), n, a[0]); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the Edge Functions of %s keep the previous keys until the API server's next reconcile: %v\n", a[0], err)
			}
		}
		if skJSON {
			if err := printJSON(cmd.OutOrStdout(), api.SigningKeyView(rec)); err != nil {
				return err
			}
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), say)
		}
		if replicaErr != nil {
			return replicaErr
		}
		return nil
	})
}

func describeKey(r secrets.SigningKeyRecord) string {
	if r.Legacy {
		return fmt.Sprintf("%s (the legacy JWT secret, HS256)", r.ID)
	}
	return fmt.Sprintf("%s (%s)", r.ID, r.Algorithm)
}

// standbyID is the key a rotation moves to when none is named: the one on standby.
func standbyID(cmd *cobra.Command, n *lifecycle.Node, ref string) (string, error) {
	set, err := n.Engine.SigningKeys(cmd.Context(), ref)
	if err != nil {
		return "", err
	}
	if !set.Migrated() {
		return "", fmt.Errorf("%s has not migrated its legacy JWT secret: run `supavise projects signing-keys migrate %s` first", ref, ref)
	}
	sb := set.Standby()
	if sb == nil {
		return "", fmt.Errorf("%s has no key on standby: create one with `supavise projects signing-keys create %s`", ref, ref)
	}
	return sb.ID, nil
}

func init() {
	signingCmd := &cobra.Command{
		Use:   "signing-keys",
		Short: "List, migrate, create, rotate, revoke and delete a project's JWT signing keys",
		Long: `A project signs its tokens with the key that is in use and trusts the keys that are in use, on standby
or previously used; a revoked key is trusted by nothing. This is the dashboard's Project settings, JWT keys page. New
projects start with a key of their own in use (see [projects] default_signing_keys); a project that was created before
signing keys keeps signing with its legacy JWT secret until it is migrated (the daemon migrates it at start when
[auth] auto_migrate_signing_keys is on). Migrating changes no token.

The usual walk: migrate, create (a key on standby), rotate (the standby key signs), wait until clients have fetched the
new key (about 20 minutes), move the previous key to standby and on, revoke it (the legacy JWT secret only after the
legacy anon and service_role API keys are disabled), delete it.`,
	}

	list := projectCmd("list <ref>", "List the project's signing keys", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			set, err := n.Engine.SigningKeys(cmd.Context(), a[0])
			if err != nil {
				return err
			}
			keys := set.Records()
			if skJSON {
				views := make([]any, len(keys))
				for i, r := range keys {
					views[i] = api.SigningKeyView(r)
				}
				return printJSON(cmd.OutOrStdout(), map[string]any{"keys": views})
			}
			if len(keys) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%s signs with its legacy JWT secret (HS256); run `supavise projects signing-keys migrate %s` to use signing keys\n", a[0], a[0])
				return nil
			}
			tw := newTable(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tALGORITHM\tSTATUS\tNOTE\tUPDATED")
			for _, r := range keys {
				note := ""
				switch {
				case r.Legacy:
					note = "legacy JWT secret"
				case r.PublicOnly:
					note = "public key only"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Algorithm, r.Status, note, r.UpdatedAt.UTC().Format(time.RFC3339))
			}
			return tw.Flush()
		})

	migrate := &cobra.Command{
		Use:   "migrate <ref> | --all",
		Short: "Make the legacy JWT secret a signing key and add a new key on standby",
		Long: `The project's JWT secret becomes the key in use, so no token changes, and a new ES256 key waits on standby.
No service restarts. With --all every project on this node that is still in legacy mode is migrated, one at a time;
a project that is migrated already is left alone, so the command can be repeated.`,
		Args: func(cmd *cobra.Command, a []string) error {
			if skAll {
				return cobra.NoArgs(cmd, a)
			}
			return cobra.ExactArgs(1)(cmd, a)
		},
		RunE: func(cmd *cobra.Command, a []string) error {
			n, err := openNode(cmd.Context())
			if err != nil {
				return err
			}
			defer n.Close()
			if !skAll {
				rec, err := n.Engine.MigrateLegacy(cmd.Context(), a[0])
				if err != nil {
					return err
				}
				return printSigningResult(cmd, rec, "legacy JWT secret of "+a[0]+" migrated: "+describeKey(rec)+" is the key in use and a new key waits on standby")
			}
			ps, err := n.Registry.ListProjects(cmd.Context())
			if err != nil {
				return err
			}
			var failed []string
			for _, p := range ps {
				set, err := n.Engine.SigningKeys(cmd.Context(), p.Ref)
				if err != nil || set.Migrated() {
					if err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", p.Ref, err)
					}
					continue
				}
				if _, err := n.Engine.MigrateLegacy(cmd.Context(), p.Ref); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", p.Ref, err)
					failed = append(failed, p.Ref)
					continue
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s migrated\n", p.Ref)
			}
			if len(failed) > 0 {
				return fmt.Errorf("could not migrate %s", strings.Join(failed, ", "))
			}
			return nil
		},
	}
	migrate.Flags().BoolVar(&skAll, "all", false, "migrate every project on this node that is in legacy mode")

	create := signingKeysCmd("create <ref>", "Add a signing key (generated, or imported with --private-jwk-file)", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, ref string, _ []string) (secrets.SigningKeyRecord, string, error) {
			in := lifecycle.CreateSigningKey{Algorithm: strings.ToUpper(skAlg)}
			if skInUse {
				in.Status = secrets.SigningInUse
			}
			if skPrivateFile != "" {
				b, err := os.ReadFile(skPrivateFile)
				if err != nil {
					return secrets.SigningKeyRecord{}, "", fmt.Errorf("--private-jwk-file: %w", err)
				}
				in.PrivateJWK = b
				if !cmd.Flags().Changed("algorithm") {
					alg, err := algorithmOfJWK(b)
					if err != nil {
						return secrets.SigningKeyRecord{}, "", fmt.Errorf("--private-jwk-file %s: %w", skPrivateFile, err)
					}
					in.Algorithm = alg
				}
			}
			rec, err := n.Engine.CreateSigningKey(cmd.Context(), ref, in)
			return rec, "key " + describeKey(rec) + " created, " + strings.ReplaceAll(string(rec.Status), "_", " "), err
		})
	create.Flags().StringVar(&skAlg, "algorithm", "es256", "es256, rs256 or hs256 (EdDSA is not available yet)")
	create.Flags().BoolVar(&skInUse, "in-use", false, "create the key and rotate to it in one step (default: on standby)")
	create.Flags().StringVar(&skPrivateFile, "private-jwk-file", "", "import this private JWK (the output of `supabase gen signing-key` works) instead of generating a key")

	move := func(use, short string, to secrets.SigningStatus, say string) *cobra.Command {
		return signingKeysCmd(use, short, cobra.ExactArgs(2),
			func(cmd *cobra.Command, n *lifecycle.Node, ref string, a []string) (secrets.SigningKeyRecord, string, error) {
				rec, err := n.Engine.SetSigningKeyStatus(cmd.Context(), ref, strings.ToLower(a[0]), to)
				return rec, "key " + describeKey(rec) + " " + say, err
			})
	}
	standby := move("standby <ref> <key-id>", "Move a previously used or revoked key to standby", secrets.SigningStandby, "is on standby")
	previously := move("previously-used <ref> <key-id>", "Move a standby key to previously used (still trusted, no longer advertised as next)", secrets.SigningPreviouslyUsed, "is previously used")
	revoke := move("revoke <ref> <key-id>", "Revoke a previously used key: nothing trusts it any more", secrets.SigningRevoked, "is revoked")
	revoke.Long = `Tokens signed with the key stop verifying on every service. Wait at least the access-token lifetime plus 15
minutes after the rotation first. Revoking the legacy JWT secret also needs the legacy anon and service_role API keys to
be disabled (the dashboard's API keys page, or the Management API), because they are signed with it, and it makes every
legacy key and every embedded legacy JWT (cron jobs, webhooks, vault secrets, functions) stop working.`

	rotate := signingKeysCmd("rotate <ref>", "Make the key on standby (or --key) the key in use", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, ref string, _ []string) (secrets.SigningKeyRecord, string, error) {
			id := strings.ToLower(skKeyID)
			if id == "" {
				var err error
				if id, err = standbyID(cmd, n, ref); err != nil {
					return secrets.SigningKeyRecord{}, "", err
				}
			}
			rec, err := n.Engine.SetSigningKeyStatus(cmd.Context(), ref, id, secrets.SigningInUse)
			if err == nil && !skJSON {
				fmt.Fprintln(cmd.ErrOrStderr(), rotateWarning)
			}
			return rec, "key " + describeKey(rec) + " is now the key in use", err
		})
	rotate.Flags().StringVar(&skKeyID, "key", "", "the key to rotate to (default: the key on standby)")

	del := signingKeysCmd("delete <ref> <key-id>", "Delete a revoked key, private half and all", cobra.ExactArgs(2),
		func(cmd *cobra.Command, n *lifecycle.Node, ref string, a []string) (secrets.SigningKeyRecord, string, error) {
			rec, err := n.Engine.DeleteSigningKey(cmd.Context(), ref, strings.ToLower(a[0]))
			return rec, "key " + describeKey(rec) + " deleted", err
		})

	trust := signingKeysCmd("trust <ref> --jwks-file <file>", "Trust the public keys of a hosted project's signing keys", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, ref string, _ []string) (secrets.SigningKeyRecord, string, error) {
			if skJWKSFile == "" {
				return secrets.SigningKeyRecord{}, "", errors.New("--jwks-file is required")
			}
			keys, err := trustedKeysFromFile(skJWKSFile)
			if err != nil {
				return secrets.SigningKeyRecord{}, "", err
			}
			var last secrets.SigningKeyRecord
			var replicaErr error
			for i, k := range keys {
				rec, err := n.Engine.AddTrustedSigningKey(cmd.Context(), ref, k)
				var re *lifecycle.ReplicaKeysError
				if errors.As(err, &re) {
					replicaErr, err = err, nil
				}
				if err != nil {
					return last, "", fmt.Errorf("%d of %d keys were added; key %d failed: %w", i, len(keys), i+1, err)
				}
				last = rec
			}
			return last, fmt.Sprintf("%d public key(s) of %s are trusted: tokens they signed verify until the keys are revoked", len(keys), ref), replicaErr
		})
	trust.Long = `Hosted Supabase cannot export the private half of a signing key, so tokens that hosted signed with a
generated key stop verifying after a move. Save the project's keys with
  curl -H "Authorization: Bearer $TOKEN" https://api.supabase.com/v1/projects/<ref>/config/auth/signing-keys > keys.json
and pass the file: every key that is not revoked is trusted for verification only, as previously used, so that sessions
survive until their tokens expire. Revoke the keys afterwards. The file may also be a JWKS ({"keys": [...]}).`
	trust.Flags().StringVar(&skJWKSFile, "jwks-file", "", "the keys: the Management API's signing-keys list, or a JWKS")

	export := projectCmd("export-jwks <ref>", "Print the public keys the project advertises (its /auth/v1/.well-known/jwks.json)", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			set, err := n.Engine.SigningKeys(cmd.Context(), a[0])
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			if err := json.Indent(&buf, set.PublicJWKS(), "", "  "); err != nil {
				return err
			}
			buf.WriteByte('\n')
			_, err = io.Copy(cmd.OutOrStdout(), &buf)
			return err
		})

	for _, c := range []*cobra.Command{list, migrate, create, standby, previously, revoke, rotate, del, trust} {
		c.Flags().BoolVar(&skJSON, "json", false, "print JSON")
	}
	signingCmd.AddCommand(list, migrate, create, rotate, standby, previously, revoke, del, trust, export)
	projectsCmd.AddCommand(signingCmd)
}

func printSigningResult(cmd *cobra.Command, rec secrets.SigningKeyRecord, say string) error {
	if skJSON {
		return printJSON(cmd.OutOrStdout(), api.SigningKeyView(rec))
	}
	fmt.Fprintln(cmd.OutOrStdout(), say)
	return nil
}
