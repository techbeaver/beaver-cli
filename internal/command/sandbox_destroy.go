package command

import (
	"errors"
	"net/http"
	"time"

	"github.com/spf13/cobra"
	"github.com/techbeaver/beaver-cli/client"
	"github.com/techbeaver/beaver-cli/internal/sandboxrules"
)

// destroyAnswer is the outcome of an unapproved DELETE. needsApproval is true when the API still wants the
// owner's approval (allowance spent, a person has the desktop): nothing was destroyed and err is nil.
type destroyAnswer struct {
	envelope      *client.Envelope
	needsApproval bool
}

// destroyWithoutApproval sends the DELETE with no confirmation token.
func destroyWithoutApproval(cmd *cobra.Command, env *Env, s *Session, id string) (destroyAnswer, error) {
	envelope, err := retryOnce429(cmd.Context(), env, func() (*client.Envelope, error) {
		return s.Client.Do(cmd.Context(), s.Token, client.Request{Method: http.MethodDelete, Path: sandboxPath(id, "")})
	})
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && sandboxrules.IsConfirmationRequired(apiErr.Code) {
			return destroyAnswer{needsApproval: true}, nil
		}
		return destroyAnswer{}, err
	}
	return destroyAnswer{envelope: envelope}, nil
}

// destroySandbox destroys one sandbox. One this connection created needs no browser approval: this CLI's
// own prompt still runs (--yes skips it), the DELETE goes straight out, and only a 428 confirmation_required
// falls back to the approval flow, without asking the prompt a second time. Any other sandbox, or an answer
// that does not say destroyNeedsApproval is false, goes through the approval flow as always.
func destroySandbox(cmd *cobra.Command, env *Env, s *Session, id string, sb map[string]any, req DestructiveRequest, assumeYes bool, wait time.Duration) (*client.Envelope, error) {
	ctx := cmd.Context()
	if !sandboxrules.OwnCreated(sb) {
		return RunDestructive(ctx, env, s, req, assumeYes, wait)
	}
	if !assumeYes && env.IsTTY {
		if err := confirmLocally(env, req); err != nil {
			return nil, err
		}
	}
	answer, err := destroyWithoutApproval(cmd, env, s, id)
	if err != nil {
		return nil, err
	}
	if !answer.needsApproval {
		return answer.envelope, nil
	}
	return RunDestructive(ctx, env, s, req, true, wait)
}
