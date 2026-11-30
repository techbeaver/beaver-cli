package command

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/cobra"
	"github.com/techbeaver/beaver-cli/client"
	"github.com/techbeaver/beaver-cli/internal/sandboxerr"
	"github.com/techbeaver/beaver-cli/internal/sandboxrules"
	"github.com/techbeaver/beaver-cli/scopes"
)

// Both are variables so a test can run the wait in milliseconds.
var (
	// recreateSlotWait bounds the wait for the old sandbox to be gone. The API's destroy normally returns only
	// once it is destroyed, so this is a safety net.
	recreateSlotWait  = 30 * time.Second
	recreatePollEvery = 2 * time.Second
)

// recreateTarget is what a swap needs to know about the sandbox it replaces.
type recreateTarget struct {
	id, project, name, subscription string
}

func newSandboxRecreateCommand(env *Env) *cobra.Command {
	var (
		assumeYes bool
		key       string
	)
	cmd := &cobra.Command{
		Use:   "recreate ID",
		Short: "Destroy a sandbox this sign in created and create a fresh one",
		Long: "Swaps a sandbox for a blank one on the same subscription, with the same name and size, with no browser\n" +
			"approval: it destroys the sandbox, waits until its slot is free, then creates the new one.\n" +
			"It works only for a sandbox this same sign in created. For any other sandbox it does nothing: use\n" +
			"beaver sandbox destroy (which needs your approval in a browser), then beaver sandbox create.\n" +
			"Everything on the old disk is lost for good. Before destroying anything it checks that the subscription is\n" +
			"active and, for a by-the-hour one, that this sign in holds billing:spend; if not, it stops\n" +
			"and nothing is destroyed. If the destroy works but the create is refused, the old sandbox is gone, no new one\n" +
			"exists, and the command exits 1 saying so. To retry after a failure run it again with the same ID and the\n" +
			"same --idempotency-key: the old sandbox is not destroyed twice and one create is never two.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := uuidArg("sandbox id", args[0])
			if err != nil {
				return err
			}
			s, err := env.Authenticate(cmd.Context())
			if err != nil {
				return err
			}
			if key == "" {
				if key, err = newIdempotencyKey(); err != nil {
					return err
				}
			}
			return recreateSandbox(cmd, env, s, id, key, assumeYes)
		},
	}
	cmd.Flags().BoolVar(&assumeYes, "yes", false, "skip this CLI's prompt (this deletes the sandbox's disk)")
	addIdempotencyKeyFlag(cmd, &key)
	return cmd
}

func recreateSandbox(cmd *cobra.Command, env *Env, s *Session, id, key string, assumeYes bool) error {
	ctx := cmd.Context()
	current, err := sandboxDo(env, s, cmd, client.Request{Method: http.MethodGet, Path: sandboxPath(id, "")})
	if err != nil {
		return err
	}
	old, err := sandboxObject(current)
	if err != nil {
		return err
	}
	target := recreateTarget{id: id, project: text(old["projectId"]), name: text(old["name"]), subscription: text(old["subscriptionId"])}
	complete := target.project != "" && target.name != "" && target.subscription != ""

	if text(old["status"]) == "destroyed" {
		if !complete {
			return fmt.Errorf("that sandbox is already destroyed and the API did not say which project, name and subscription it had. Use beaver sandbox create to make a new one")
		}
		return createReplacement(cmd, env, s, target, key)
	}
	if !sandboxrules.OwnCreated(old) {
		return fmt.Errorf("this sign in did not create that sandbox, so it cannot be swapped without your approval in a browser, and nothing was destroyed. Use beaver sandbox destroy, then beaver sandbox create")
	}
	if !complete {
		return fmt.Errorf("the API did not say which project, name and subscription that sandbox has, so nothing was destroyed. Use beaver sandbox destroy and beaver sandbox create instead")
	}
	if err := replacementLooksPossible(cmd, env, s, target.subscription); err != nil {
		return err
	}
	if !assumeYes && env.IsTTY {
		req := DestructiveRequest{Action: "recreate", ResourceType: "sandbox", ResourceID: id, ResourceName: id, Preview: map[string]any{
			"name": target.name, "status": text(old["status"]),
			"whatGoes":     "the sandbox and everything on its disk",
			"whatSurvives": "nothing of the sandbox; a blank one with the same name is created on the same subscription",
		}}
		if err := confirmLocally(env, req); err != nil {
			return err
		}
	}

	answer, err := destroyWithoutApproval(cmd, env, s, id)
	if err != nil {
		return fmt.Errorf("%w\nThe sandbox may not have been destroyed: check beaver sandbox get %s. To retry, run this command again with --idempotency-key %s", sandboxerr.Describe(err), id, key)
	}
	if answer.needsApproval {
		return fmt.Errorf("the platform wants your approval in a browser for this destroy right now (this sign in has used its hourly allowance of unattended destroys, or a person has taken over the desktop), so nothing was destroyed. Use beaver sandbox destroy to get an approval link, or try again later")
	}
	if reason := waitUntilGone(ctx, env, s, id, answer); reason != "" {
		return notRecreated(id, key, reason)
	}
	return createReplacement(cmd, env, s, target, key)
}

// replacementLooksPossible refuses a swap BEFORE anything is destroyed when the new sandbox would certainly be
// refused: the subscription cannot be read, is not active, or is by the hour and this session cannot spend.
func replacementLooksPossible(cmd *cobra.Command, env *Env, s *Session, subscription string) error {
	envelope, err := sandboxDo(env, s, cmd, client.Request{Method: http.MethodGet, Path: "/sandbox/subscriptions/" + subscription})
	if err != nil {
		return fmt.Errorf("the sandbox's subscription could not be read, so it is not known whether a new sandbox could be created, and nothing was destroyed. Try again later, or use beaver sandbox destroy and beaver sandbox create")
	}
	sub, err := sandboxObject(envelope)
	if err != nil {
		return fmt.Errorf("the sandbox's subscription could not be read, so it is not known whether a new sandbox could be created, and nothing was destroyed. Try again later, or use beaver sandbox destroy and beaver sandbox create")
	}
	if text(sub["status"]) != "active" {
		return fmt.Errorf("the sandbox's subscription is not active, so a new sandbox could not be created and nothing was destroyed. Check the subscription in the portal")
	}
	if text(sub["billingMode"]) == "hourly" && !scopes.Has(s.Scopes, scopes.BillingSpend) {
		return fmt.Errorf("this sandbox is on a by-the-hour subscription and this sign in does not hold billing:spend, so the new sandbox could not be created and nothing was destroyed. Create a new one from the portal, or use a monthly slot")
	}
	return nil
}

// waitUntilGone returns "" once the old sandbox is destroyed, or a sentence saying why it is not.
func waitUntilGone(ctx context.Context, env *Env, s *Session, id string, answer destroyAnswer) string {
	if obj, err := sandboxObject(answer.envelope); err == nil && text(obj["status"]) == "destroyed" {
		return ""
	}
	deadline := time.Now().Add(recreateSlotWait)
	for {
		envelope, err := s.Client.Do(ctx, s.Token, client.Request{Method: http.MethodGet, Path: sandboxPath(id, "")})
		if err == nil {
			if obj, derr := sandboxObject(envelope); derr == nil {
				switch text(obj["status"]) {
				case "destroyed":
					return ""
				case "destroy_failed":
					return "the old sandbox's destroy did not finish, so its slot is still held and a new sandbox cannot be created yet. TechBeaver retries it automatically"
				}
			}
		}
		if time.Now().After(deadline) {
			return "the old sandbox was still being destroyed when the wait ran out, so its slot was not free yet"
		}
		if !retryWait(ctx, recreatePollEvery) {
			return "the wait was cancelled before the old sandbox's slot was free"
		}
	}
}

// createReplacement creates the new sandbox. The Idempotency-Key is the user's key joined to the OLD sandbox's
// id: a swap's create body is the same every time, so the user's key alone would let a later swap, of the
// replacement itself, replay this create's stored answer and report a sandbox that no longer exists.
func createReplacement(cmd *cobra.Command, env *Env, s *Session, t recreateTarget, key string) error {
	body := map[string]any{"projectId": t.project, "name": t.name, "subscriptionId": t.subscription}
	req := client.Request{Method: http.MethodPost, Path: "/sandbox/sandboxes", Body: body}
	derived := sandboxrules.RecreateCreateKey(key, t.id)
	envelope, err := retryOnce429(cmd.Context(), env, func() (*client.Envelope, error) {
		return sendKeyed(cmd.Context(), env, s, req, derived, "a second sandbox", is429)
	})
	if err != nil {
		return notRecreated(t.id, key, sandboxerr.Describe(err).Error())
	}
	item, err := sandboxObject(envelope)
	if err != nil {
		return notRecreated(t.id, key, "the create call was sent but its answer could not be read, so check beaver sandbox list before trying again")
	}
	if !sandboxrules.ReplacementAlive(item, t.id) {
		return notRecreated(t.id, key, "the API did not return a live new sandbox, so check beaver sandbox list and make one with beaver sandbox create if none is there")
	}
	fmt.Fprintln(env.Err, "The old sandbox was destroyed and a new, blank one was created on the same subscription.")
	return renderSandboxObject(env, envelope)
}

// notRecreated is the failure after the destroy worked: the old sandbox is gone and no new one exists.
func notRecreated(oldID, key, reason string) error {
	return fmt.Errorf("the old sandbox %s was destroyed, but the new one was NOT created. The old sandbox is gone and no new one exists. Why: %s\n"+
		"Do not retry in a loop. When the cause is fixed, run beaver sandbox recreate %s --idempotency-key %s (it only creates), or beaver sandbox create",
		oldID, reason, oldID, key)
}
