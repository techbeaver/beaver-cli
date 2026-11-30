package sandboxrules

import (
	"strings"
	"unicode/utf8"
)

// MaxIdempotencyKeyLen is the longest Idempotency-Key the API accepts.
const MaxIdempotencyKeyLen = 255

// RecreateRecoveryNote is what cannot be recovered after a swap.
const RecreateRecoveryNote = "The old sandbox and everything on its disk are deleted and cannot be recovered. Nothing is kept as a backup."

// OwnCreated reports whether a sandbox read says this connection may destroy it without approval.
// Anything other than an explicit false (a missing field, a string) means approval is needed.
func OwnCreated(sb map[string]any) bool {
	needs, ok := sb["destroyNeedsApproval"].(bool)
	return ok && !needs
}

// RecreateCreateKey joins the caller's key to the OLD sandbox's id, within the API's 255 character
// limit and keeping the id, so a later swap of the replacement can never replay this create's answer.
func RecreateCreateKey(key, oldID string) string {
	key = strings.TrimSpace(key)
	room := MaxIdempotencyKeyLen - len(oldID) - 1
	if room < 0 {
		room = 0
	}
	if len(key) > room {
		key = key[:room]
		for key != "" && !utf8.ValidString(key) {
			key = key[:len(key)-1]
		}
	}
	return key + ":" + oldID
}

// IsConfirmationRequired reports whether an API error code sends a destroy to the owner's approval.
func IsConfirmationRequired(code string) bool {
	return strings.ToLower(strings.TrimSpace(code)) == "confirmation_required"
}

// ReplacementAlive reports whether a create answer describes a live new sandbox: it has an id, the id
// is not the old one, and it is not destroyed.
func ReplacementAlive(item map[string]any, oldID string) bool {
	id, _ := item["id"].(string)
	status, _ := item["status"].(string)
	return id != "" && id != oldID && status != "destroyed"
}
