package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/supavise/supavise/internal/app"
	"github.com/supavise/supavise/internal/branching"
	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/functions"
	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
)

var projectsCmd = &cobra.Command{
	Use:   "projects",
	Short: "Create and manage projects",
	Long: `Projects run as units of their own: PostgreSQL, GoTrue and PostgREST. These commands
call the lifecycle library in this process and need the system cluster to be running
(supavise system init). Run them as the user that owns the state directory (supavise).`,
}

var (
	pName, pOrg, pClass, pRef, pRegion string
	pJSON, pShowKeys                   bool
	pSkipBackup                        bool
	// Files that carry the credentials of a project moved from hosted Supabase.
	pJWTSecretFile, pAnonKeyFile, pServiceKeyFile string
	// How the project signs its tokens: --signing-keys, a key of its own, and the public keys of a hosted project.
	pSigning, pSigningKeyFile, pTrustedJWKSFile string
)

type projectView struct {
	Ref      string              `json:"ref"`
	Name     string              `json:"name"`
	Status   string              `json:"status"`
	Class    string              `json:"class"`
	Region   string              `json:"region"`
	APIURL   string              `json:"api_url"`
	Ports    config.ProjectPorts `json:"ports"`
	Versions map[string]string   `json:"versions"`
	Limits   config.Limits       `json:"limits"`
	Keys     *keyView            `json:"keys,omitempty"`
}

type keyView struct {
	PublishableKey string `json:"publishable_key"`
	SecretKey      string `json:"secret_key"`
	AnonKey        string `json:"anon_key"`
	ServiceRoleKey string `json:"service_role_key"`
	JWTSecret      string `json:"jwt_secret"`
	DBPassword     string `json:"db_password"`
}

func viewKeys(k *secrets.ProjectKeys) *keyView {
	return &keyView{PublishableKey: k.PublishableKey, SecretKey: k.SecretKey, AnonKey: k.AnonKey,
		ServiceRoleKey: k.ServiceRoleKey, JWTSecret: k.JWTSecret, DBPassword: k.DBPassword}
}

func viewOf(cfg *config.Config, p *registry.Project) projectView {
	scheme := "https"
	if cfg.TLS.Mode == "off" {
		scheme = "http"
	}
	return projectView{Ref: p.Ref, Name: p.Name, Status: string(p.Status), Class: p.Class, Region: p.Region,
		APIURL: scheme + "://" + cfg.ProjectHost(p.Ref), Ports: cfg.PortsFor(p.Ref, p.Seq), Versions: p.Versions, Limits: p.Limits}
}

func printProject(w io.Writer, v projectView) {
	fmt.Fprintf(w, "ref:       %s\nname:      %s\nstatus:    %s\nclass:     %s\napi url:   %s\npostgres:  127.0.0.1:%d\ngotrue:    127.0.0.1:%d\npostgrest: 127.0.0.1:%d\n",
		v.Ref, v.Name, v.Status, v.Class, v.APIURL, v.Ports.Postgres, v.Ports.GoTrue, v.Ports.PostgREST)
	if k := v.Keys; k != nil {
		fmt.Fprintf(w, "publishable key:  %s\nsecret key:       %s\nanon key:         %s\nservice_role key: %s\njwt secret:       %s\ndb password:      %s\n",
			k.PublishableKey, k.SecretKey, k.AnonKey, k.ServiceRoleKey, k.JWTSecret, k.DBPassword)
	}
}

func projectCmd(use, short string, args cobra.PositionalArgs, run func(cmd *cobra.Command, n *lifecycle.Node, args []string) error) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: args, RunE: func(cmd *cobra.Command, a []string) error {
		n, err := openNode(cmd.Context())
		if err != nil {
			return err
		}
		defer n.Close()
		return run(cmd, n, a)
	}}
}

func init() {
	create := projectCmd("create", "Create a project and wait until it is healthy", cobra.NoArgs,
		func(cmd *cobra.Command, n *lifecycle.Node, _ []string) error {
			dataAPI, err := dataAPIFromFlags(cmd)
			if err != nil {
				return err
			}
			req := lifecycle.CreateRequest{Name: pName, OrgSlug: pOrg, Class: pClass, Ref: pRef, Region: pRegion, DataAPI: dataAPI, Signing: strings.ToLower(pSigning)}
			var trusted []json.RawMessage
			if pJWTSecretFile != "" || pAnonKeyFile != "" || pServiceKeyFile != "" || pSigningKeyFile != "" {
				// The legacy keys name the ref, so the ref is fixed before they are signed.
				if req.Ref == "" {
					req.Ref = secrets.NewRef()
				} else if !secrets.ValidRef(req.Ref) {
					return fmt.Errorf("--ref %q is not a valid project ref (20 lowercase letters)", req.Ref)
				}
				keys, err := projectKeysFromFiles(req.Ref, time.Now(), pJWTSecretFile, pAnonKeyFile, pServiceKeyFile)
				if err != nil {
					return err
				}
				if pSigningKeyFile != "" {
					if pSigning != "" {
						return errors.New("--signing-key-file and --signing-keys both say how the project signs: give one")
					}
					rec, err := signingKeyFromFile(req.Ref, pSigningKeyFile, time.Now())
					if err != nil {
						return err
					}
					if keys == nil {
						if keys, err = secrets.NewProjectKeys(req.Ref, time.Now()); err != nil {
							return err
						}
					}
					// The key is the first one in use; the project's JWT secret stays as the legacy key, previously used.
					if err := keys.UseSigningKey(req.Ref, rec, time.Now()); err != nil {
						return err
					}
				}
				req.Keys = keys
			}
			if req.Signing == "" && req.Keys != nil && req.Keys.Signing == nil {
				// Keys that are given carry no signing keys of their own: the node's choice applies to them too, as it
				// does to generated keys (the engine leaves given keys in legacy mode when none is named).
				req.Signing = n.Cfg.Projects.SigningKeys()
			}
			if pTrustedJWKSFile != "" {
				if req.Signing == config.SigningKeysLegacy || (req.Signing == "" && req.Keys == nil && n.Cfg.Projects.SigningKeys() == config.SigningKeysLegacy) {
					return errors.New("--trusted-jwks-file needs a project with signing keys: pass --signing-keys es256 or rs256 (this node's [projects] default_signing_keys is legacy)")
				}
				var err error
				if trusted, err = trustedKeysFromFile(pTrustedJWKSFile); err != nil {
					return err
				}
			}
			p, err := n.Engine.Create(cmd.Context(), req)
			if err != nil {
				return err
			}
			for i, k := range trusted {
				if _, err := n.Engine.AddTrustedSigningKey(cmd.Context(), p.Ref, k); err != nil {
					var re *lifecycle.ReplicaKeysError
					if !errors.As(err, &re) {
						return fmt.Errorf("project %s was created, but trusting key %d of %d from --trusted-jwks-file failed (add the rest with `supavise projects signing-keys trust %s --jwks-file %s`): %w", p.Ref, i+1, len(trusted), p.Ref, pTrustedJWKSFile, err)
					}
				}
			}
			if len(trusted) > 0 && n.Cfg.Functions.Enabled {
				if err := syncFunctions(cmd.Context(), n, p.Ref); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: the Edge Functions of %s learn the trusted keys at the API server's next reconcile: %v\n", p.Ref, err)
				}
			}
			v := viewOf(n.Cfg, p)
			if pShowKeys {
				k, err := n.Engine.Keys(cmd.Context(), p.Ref)
				if err != nil {
					return err
				}
				v.Keys = viewKeys(k)
			}
			if pJSON {
				return printJSON(cmd.OutOrStdout(), v)
			}
			printProject(cmd.OutOrStdout(), v)
			return nil
		})
	create.Long = `Creates a project and waits until it is healthy.

To move a project from hosted Supabase and keep the keys its app holds, save the hosted project's
legacy JWT secret (Project settings, JWT keys, Legacy JWT secret) in a file and pass it with
--jwt-secret-file. GoTrue, PostgREST, Realtime and Storage then accept the anon and service_role
keys the app already has. The proxy accepts such a key when its ref claim names the project, so also
pass the hosted project's ref with --ref. To keep the two keys whatever the ref, save them in files
and pass --anon-key-file and --service-role-key-file: they must verify under the secret and carry
their roles. The publishable and secret keys (sb_...) and every password are new.

A new project signs its tokens with a key of its own (see --signing-keys and [projects] default_signing_keys), and the
JWT secret stays trusted, so the anon and service_role keys keep working. Hosted cannot export its own signing keys:
users' access tokens that hosted signed with one stop verifying after a move. Save the hosted project's keys
(GET /v1/projects/<ref>/config/auth/signing-keys) in a file and pass it with --trusted-jwks-file to keep those
tokens valid until they expire; revoke the keys afterwards (supavise projects signing-keys).`
	create.Flags().StringVar(&pName, "name", "", "project name (default: the ref)")
	create.Flags().StringVar(&pOrg, "org", "", "organization slug (default \"default\", created on first use)")
	create.Flags().StringVar(&pClass, "size", "", fmt.Sprintf("compute size %v (default %s; a size named here must fit the node, see `projects sizes`)", lifecycle.ClassNames(), lifecycle.DefaultClass))
	create.Flags().StringVar(&pClass, "class", "", "same as --size")
	_ = create.Flags().MarkHidden("class")
	create.Flags().StringVar(&pRef, "ref", "", "force the ref (20 lowercase letters); default random")
	create.Flags().StringVar(&pRegion, "region", "", "AWS region code shown for the project (default: region in the config, us-east-1)")
	addDataAPIFlags(create)
	create.Flags().StringVar(&pJWTSecretFile, "jwt-secret-file", "", "use the JWT secret in this file (a project moved from hosted Supabase keeps the anon and service_role keys its app holds)")
	create.Flags().StringVar(&pAnonKeyFile, "anon-key-file", "", "with --jwt-secret-file: keep this anon key as it is, accepted whatever the project's ref")
	create.Flags().StringVar(&pServiceKeyFile, "service-role-key-file", "", "with --jwt-secret-file: keep this service_role key as it is, accepted whatever the project's ref")
	create.Flags().StringVar(&pSigning, "signing-keys", "", "how the project signs its tokens: es256 or rs256 (a key of its own in use, the JWT secret kept for the anon and service_role keys) or legacy (HS256 with the JWT secret); default: the node's [projects] default_signing_keys")
	create.Flags().StringVar(&pSigningKeyFile, "signing-key-file", "", "make the private JWK in this file the first key in use (the output of `supabase gen signing-key` works); the JWT secret stays as the legacy key")
	create.Flags().StringVar(&pTrustedJWKSFile, "trusted-jwks-file", "", "trust the public keys in this file (a hosted project's signing-keys list or a JWKS) for verification, so tokens that hosted signed with a key it cannot export stay valid until they expire")
	create.Flags().BoolVar(&pShowKeys, "show-keys", false, "print the project's keys and database password")
	create.Flags().BoolVar(&pJSON, "json", false, "print JSON")

	list := projectCmd("list", "List projects", cobra.NoArgs, func(cmd *cobra.Command, n *lifecycle.Node, _ []string) error {
		ps, err := n.Registry.ListProjects(cmd.Context())
		if err != nil {
			return err
		}
		if pJSON {
			vs := make([]projectView, 0, len(ps))
			for i := range ps {
				vs = append(vs, viewOf(n.Cfg, &ps[i]))
			}
			return printJSON(cmd.OutOrStdout(), vs)
		}
		t := newTable(cmd.OutOrStdout())
		fmt.Fprintln(t, "REF\tNAME\tSTATUS\tCLASS\tPOSTGRES")
		for _, p := range ps {
			fmt.Fprintf(t, "%s\t%s\t%s\t%s\t127.0.0.1:%d\n", p.Ref, p.Name, p.Status, p.Class, n.Cfg.PortsFor(p.Ref, p.Seq).Postgres)
		}
		return t.Flush()
	})
	list.Flags().BoolVar(&pJSON, "json", false, "print JSON")

	get := projectCmd("get <ref>", "Show one project", cobra.ExactArgs(1), func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
		p, err := n.Registry.GetProject(cmd.Context(), a[0])
		if err != nil {
			return err
		}
		v := viewOf(n.Cfg, p)
		if pShowKeys {
			k, err := n.Engine.Keys(cmd.Context(), p.Ref)
			if err != nil {
				return err
			}
			v.Keys = viewKeys(k)
		}
		if pJSON {
			return printJSON(cmd.OutOrStdout(), v)
		}
		printProject(cmd.OutOrStdout(), v)
		return nil
	})
	get.Flags().BoolVar(&pShowKeys, "show-keys", false, "print the project's keys and database password")
	get.Flags().BoolVar(&pJSON, "json", false, "print JSON")

	pause := projectCmd("pause <ref>", "Stop GoTrue, PostgREST and PostgreSQL; keep the data", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			if err := n.Engine.Pause(cmd.Context(), a[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s paused\n", a[0])
			return nil
		})
	resume := projectCmd("resume <ref>", "Start a paused project", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			if err := n.Engine.Resume(cmd.Context(), a[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s resumed\n", a[0])
			return nil
		})
	del := projectCmd("delete <ref>", "Delete a project: final base backup, tenants, units, data", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			// The final base backup waits for its WAL to be archived through the daemon's
			// relay; serve the sockets nobody answers while the daemon is down.
			_, stopRelay := app.StartWALRelay(cmd.Context(), n.Cfg, newLogger(n.Cfg), true, a[0])
			defer stopRelay()
			if err := deleteProjectOrBranch(cmd.Context(), n, a[0], pSkipBackup); err != nil {
				return err
			}
			// The Edge Functions tree lives in the runtime's state directory, not in the
			// project's: remove it now rather than at the next reconcile of a running daemon.
			if err := functions.RemoveFiles(n.Cfg, a[0]); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: removing the Edge Functions files of %s: %v\n", a[0], err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s deleted\n", a[0])
			return nil
		})
	del.Long = `Takes a final base backup (unless --skip-final-backup), removes the project's read replicas, its
tenants and units, and deletes its data. The replicas go first: this command marks them for removal and the
leader's daemon removes them on their nodes. While one is still there the command stops and names it; run it
again when ` + "`supavise replicas ls`" + ` no longer lists it.

A branch is deleted the way ` + "`supavise branches delete`" + ` deletes it: a branch that is not persistent takes no final
backup and leaves nothing in the archive, and the parent records branch.deleted.`
	del.Flags().BoolVar(&pSkipBackup, "skip-final-backup", false, "delete without the final base backup (the data is gone)")

	rotate := projectCmd("rotate-keys <ref>", "Issue a new JWT secret and API keys and restart GoTrue and PostgREST", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			k, err := n.Engine.RotateKeys(cmd.Context(), a[0])
			// The read replicas run on other servers, which this command cannot reach: the daemon restarts
			// their PostgREST when the change is made through the Management API. The new keys are in
			// force, so they are printed first and the replicas are named after them.
			var replicaErr *lifecycle.ReplicaKeysError
			if errors.As(err, &replicaErr) && k != nil {
				err = nil
			} else {
				replicaErr = nil
			}
			if err != nil {
				return err
			}
			// Functions check JWTs against the project's secret from a file: write the new one
			// now instead of at the next reconcile of a running API server (up to
			// [functions] reconcile_seconds of 401s for the new keys and 200s for the old).
			if n.Cfg.Functions.Enabled {
				if err := syncFunctions(cmd.Context(), n, a[0]); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: the Edge Functions of %s still check the old JWT secret until the API server's next reconcile: %v\n", a[0], err)
				}
			}
			if pJSON {
				if err := printJSON(cmd.OutOrStdout(), viewKeys(k)); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "keys of %s rotated\npublishable key:  %s\nsecret key:       %s\nanon key:         %s\nservice_role key: %s\n",
					a[0], k.PublishableKey, k.SecretKey, k.AnonKey, k.ServiceRoleKey)
			}
			if replicaErr != nil {
				return replicaErr
			}
			return nil
		})
	rotate.Flags().BoolVar(&pJSON, "json", false, "print JSON")

	health := projectCmd("health <ref>", "Check each service with a real request", cobra.ExactArgs(1),
		func(cmd *cobra.Command, n *lifecycle.Node, a []string) error {
			hs, err := n.Engine.Health(cmd.Context(), a[0])
			if err != nil {
				return err
			}
			if pJSON {
				if err := printJSON(cmd.OutOrStdout(), hs); err != nil {
					return err
				}
			} else {
				healthTable(cmd.OutOrStdout(), hs)
			}
			if !healthy(hs) {
				return fmt.Errorf("project %s is not healthy", a[0])
			}
			return nil
		})
	health.Flags().BoolVar(&pJSON, "json", false, "print JSON")

	projectsCmd.AddCommand(create, list, get, pause, resume, del, rotate, health)
	rootCmd.AddCommand(projectsCmd)
}

// deleteProjectOrBranch deletes a project, or a branch through the branch service, which keeps the rules of
// branches: no final backup and no archive for one that is not persistent, and the parent's
// branch.deleted event. Deleting a branch as a project would leave its WAL and base backups behind.
func deleteProjectOrBranch(ctx context.Context, n *lifecycle.Node, ref string, skipFinalBackup bool) error {
	if p, err := n.Registry.GetProject(ctx, ref); err == nil && p.Branch != nil {
		svc, err := newBranching(ctx, n.Cfg, n)
		if err != nil {
			return err
		}
		defer svc.Drain(context.Background())
		_, err = svc.Delete(ctx, ref, branching.DeleteOptions{SkipFinalBackup: skipFinalBackup})
		return err
	}
	return deleteProject(ctx, n, ref, skipFinalBackup)
}
