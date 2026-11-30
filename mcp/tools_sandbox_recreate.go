package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/techbeaver/beaver-cli/client"
	"github.com/techbeaver/beaver-cli/internal/sandboxrules"
	"github.com/techbeaver/beaver-cli/scopes"
)

// A connection may destroy a sandbox it created itself and swap it for a fresh one. The API decides who may:
// a sandbox read by this connection carries destroyNeedsApproval, false when this same connection created it,
// and the DELETE then needs no browser approval (counted, at most 20 an hour per connection, and refused while a
// person has the desktop). When the API still answers 428 confirmation_required, recreate_sandbox stops with
// nothing destroyed. This package has no destroy_sandbox tool, so there is no approval flow to fall back to.
//
// A sandbox name is customer text. It is copied into the create call's body as data and never put into a
// summary, a reason or a next step.

// Both are variables so a test can run the wait in milliseconds.
var (
	// recreateSlotWait bounds how long recreate_sandbox waits for the old sandbox to be gone. The API's destroy
	// normally returns only once it is destroyed, so this is a safety net.
	recreateSlotWait  = 30 * time.Second
	recreatePollEvery = 2 * time.Second
)

// RecreateResult is what recreate_sandbox returns. Status says exactly how far it got, so the old sandbox
// being gone and the new one not existing is never a silent half state.
type RecreateResult struct {
	Status         string         `json:"status" jsonschema:"recreated when the new sandbox exists; destroyed_not_recreated when the old sandbox is gone and the new one was NOT created (reason says why)"`
	Summary        string         `json:"summary" jsonschema:"what happened, in one line, safe to show the customer"`
	DestroyedID    string         `json:"destroyedSandboxId,omitempty" jsonschema:"the sandbox that was destroyed"`
	Item           map[string]any `json:"item,omitempty" jsonschema:"the new sandbox, exactly as the TechBeaver API returned it; present only when status is recreated"`
	ReasonCode     string         `json:"reasonCode,omitempty" jsonschema:"the API's code for why the new sandbox was not created"`
	Reason         string         `json:"reason,omitempty" jsonschema:"why the new sandbox was not created, in words for the customer"`
	NextStep       string         `json:"nextStep" jsonschema:"what to tell the customer or do now"`
	RecoveryNote   string         `json:"recoveryNote,omitempty" jsonschema:"what cannot be recovered"`
	DestroyDetails map[string]any `json:"destroyed,omitempty" jsonschema:"the API's answer to the destroy"`
}

func registerSandboxRecreateTool(r *Registry) {
	register(r, toolSpec{
		Name:        "recreate_sandbox",
		Title:       "Destroy a sandbox you created and create a fresh one",
		Scopes:      []string{scopes.SandboxDestroy, scopes.SandboxWrite},
		Destructive: true,
		Description: "Swaps a sandbox for a fresh one in one call, with no approval link: it destroys the sandbox, waits until its slot is free, then creates a new sandbox on the same subscription with the same name and size. " +
			"It works only for a sandbox THIS connection created itself (get_sandbox shows item.destroyNeedsApproval false). For any other sandbox it does nothing: the account owner has to destroy it with beaver sandbox destroy, which needs their approval in a browser, and then create_sandbox makes a new one. " +
			"Everything on the old sandbox's disk is lost for good. If the destroy works but the create is refused (a by-the-hour subscription without the billing:spend permission, sandboxes paused, a creation limit), the result says status destroyed_not_recreated with the reason: the old sandbox is gone, no new one exists, so tell the customer plainly and do not retry in a loop. Before it destroys anything it checks that the subscription is active and, for a by-the-hour subscription, that this connection has billing:spend; if not it refuses and nothing is destroyed. " +
			"A connection may destroy a limited number of its own sandboxes an hour; past that the call is refused and nothing is destroyed. If a call fails part way, call it again with the same sandboxId and the same idempotencyKey: the old sandbox is not destroyed twice and one create is never two.",
	}, func(ctx context.Context, deps *Deps, call *Call, in struct {
		SandboxID      string `json:"sandboxId" jsonschema:"the sandbox this connection created, from list_sandboxes"`
		IdempotencyKey string `json:"idempotencyKey" jsonschema:"a unique string you generate once for this swap; reuse exactly the same value if you retry"`
	}) (*RecreateResult, error) {
		return recreateSandbox(ctx, deps, call, in.SandboxID, in.IdempotencyKey)
	})
}

func recreateSandbox(ctx context.Context, deps *Deps, call *Call, rawID, key string) (*RecreateResult, error) {
	id, err := sandboxIDArg(rawID)
	if err != nil {
		return nil, err
	}
	if err := requireIdempotencyKey(key); err != nil {
		return nil, err
	}
	old, err := sandboxGet(ctx, deps, call, "/sandbox/sandboxes/"+id, nil)
	if err != nil {
		return nil, err
	}
	project, name, sub := pick(old, "projectId"), pick(old, "name"), pick(old, "subscriptionId")
	if pick(old, "status") == "destroyed" {
		// A retry after the destroy: the same derived key replays the first create's answer, or makes the replacement now.
		if project == "" || name == "" || sub == "" {
			return nil, fmt.Errorf("that sandbox is already destroyed and the API did not say which project, name and subscription it had. Use create_sandbox to make a new one")
		}
		res := &RecreateResult{DestroyedID: id, RecoveryNote: sandboxrules.RecreateRecoveryNote}
		return createReplacement(ctx, deps, call, res, id, key, project, name, sub), nil
	}
	if !sandboxrules.OwnCreated(old) {
		return nil, fmt.Errorf("this connection did not create that sandbox, so it cannot be swapped without the account owner's approval and nothing was destroyed. The owner can destroy it with beaver sandbox destroy (it gives them an approval link), then create_sandbox makes a new one")
	}
	if project == "" || name == "" || sub == "" {
		return nil, fmt.Errorf("the API did not say which project, name and subscription that sandbox has, so nothing was destroyed. Use beaver sandbox destroy and create_sandbox instead")
	}
	if err := replacementLooksPossible(ctx, deps, call, sub); err != nil {
		return nil, err
	}

	gone, needsApproval, err := destroyWithoutApproval(ctx, deps, call, id)
	if err != nil {
		return nil, err
	}
	if needsApproval {
		return nil, fmt.Errorf("the API wants the account owner's approval for this destroy right now (this connection has used its hourly allowance of unattended destroys, or a person has taken over the desktop), so nothing was destroyed. The owner can use beaver sandbox destroy to approve it in a browser, or try again later")
	}
	res := &RecreateResult{DestroyedID: id, DestroyDetails: omitSecrets(gone), RecoveryNote: sandboxrules.RecreateRecoveryNote}
	if reason := waitUntilGone(ctx, deps, call, id, gone); reason != "" {
		return notRecreated(res, "slot_not_free", reason), nil
	}
	return createReplacement(ctx, deps, call, res, id, key, project, name, sub), nil
}

// destroyWithoutApproval makes the unapproved DELETE. needsApproval is true when the API still wants the
// owner's approval: nothing was destroyed and err is nil.
func destroyWithoutApproval(ctx context.Context, deps *Deps, call *Call, id string) (item map[string]any, needsApproval bool, err error) {
	env, derr := deps.Client.Do(ctx, call.Session.Token, client.Request{Method: http.MethodDelete, Path: "/sandbox/sandboxes/" + id})
	if derr != nil {
		var apiErr *client.APIError
		if errors.As(derr, &apiErr) && sandboxrules.IsConfirmationRequired(apiErr.Code) {
			return nil, true, nil
		}
		return nil, false, describeSandboxError(derr)
	}
	item, _ = client.DecodeObject(env)
	return item, false, nil
}

// waitUntilGone returns "" once the old sandbox is destroyed, or a sentence saying why it is not.
func waitUntilGone(ctx context.Context, deps *Deps, call *Call, id string, answer map[string]any) string {
	if pick(answer, "status") == "destroyed" {
		return ""
	}
	deadline := time.Now().Add(recreateSlotWait)
	for {
		sb, err := sandboxGet(ctx, deps, call, "/sandbox/sandboxes/"+id, nil)
		if err == nil && pick(sb, "status") == "destroyed" {
			return ""
		}
		if err == nil && pick(sb, "status") == "destroy_failed" {
			return "the old sandbox's destroy did not finish, so its slot is still held and a new sandbox cannot be created yet. TechBeaver retries it automatically"
		}
		if time.Now().After(deadline) {
			return "the old sandbox was still being destroyed when the wait ran out, so its slot was not free yet"
		}
		select {
		case <-ctx.Done():
			return "the wait was cancelled before the old sandbox's slot was free"
		case <-time.After(recreatePollEvery):
		}
	}
}

func notRecreated(res *RecreateResult, code, reason string) *RecreateResult {
	res.Status = "destroyed_not_recreated"
	res.ReasonCode = code
	res.Reason = reason
	res.Summary = "The old sandbox was destroyed, but the new one was NOT created."
	res.NextStep = "Tell the customer plainly that the old sandbox is gone and no new one exists, and why (reason). Do not retry in a loop. When the cause is fixed, make a new one with create_sandbox."
	return res
}

// apiErrorCode is the API's code for an error, or create_refused when it has none.
func apiErrorCode(err error) string {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && normaliseCode(apiErr.Code) != "" {
		return normaliseCode(apiErr.Code)
	}
	return "create_refused"
}

// replacementLooksPossible refuses a swap BEFORE anything is destroyed when the new sandbox would certainly be
// refused: the subscription cannot be read, is not active, or is by the hour and this connection may not spend.
// It cannot see everything (a pause, a creation limit), which is why the result still has destroyed_not_recreated.
func replacementLooksPossible(ctx context.Context, deps *Deps, call *Call, sub string) error {
	s, err := sandboxGet(ctx, deps, call, "/sandbox/subscriptions/"+sub, nil)
	if err != nil {
		return fmt.Errorf("the sandbox's subscription could not be read, so it is not known whether a new sandbox could be created, and nothing was destroyed. Try again later, or use beaver sandbox destroy and create_sandbox")
	}
	if pick(s, "status") != "active" {
		return fmt.Errorf("the sandbox's subscription is not active, so a new sandbox could not be created and nothing was destroyed. Tell the customer to check the subscription in the portal")
	}
	if pick(s, "billingMode") == "hourly" && !call.Session.Identity.Has(scopes.BillingSpend) {
		return fmt.Errorf("this sandbox is on a by-the-hour subscription and this connection does not have the billing:spend permission, so it could not create the new sandbox and nothing was destroyed. The account owner can create the sandbox themselves, or use a monthly slot")
	}
	return nil
}

// createReplacement creates the new sandbox and fills the result. The Idempotency-Key is the caller's key joined
// to the OLD sandbox's id, so a later swap of the replacement itself can never replay this create's answer.
func createReplacement(ctx context.Context, deps *Deps, call *Call, res *RecreateResult, oldID, key, project, name, sub string) *RecreateResult {
	body := map[string]any{"projectId": project, "name": name, "subscriptionId": sub}
	env, err := deps.Client.Do(ctx, call.Session.Token, client.Request{
		Method: http.MethodPost, Path: "/sandbox/sandboxes", Body: body,
		Headers: idempotencyHeaders(sandboxrules.RecreateCreateKey(key, oldID)),
	})
	if err != nil {
		return notRecreated(res, apiErrorCode(err), describeSandboxError(err).Error())
	}
	item, err := client.DecodeObject(env)
	if err != nil {
		return notRecreated(res, "unreadable_create_answer", "the create call was sent but its answer could not be read, so check list_sandboxes before trying again")
	}
	if !sandboxrules.ReplacementAlive(item, oldID) {
		return notRecreated(res, "replacement_not_alive", "the API did not return a live new sandbox, so check list_sandboxes and make one with create_sandbox if none is there")
	}
	res.Status = "recreated"
	res.Summary = "The old sandbox was destroyed and a new one was created on the same subscription. The new sandbox is in item."
	res.Item = omitSecrets(item)
	res.NextStep = "The new sandbox is a blank machine: nothing from the old disk is in it. Use item.id from now on, and stop it with stop_sandbox when the work is done."
	return res
}
