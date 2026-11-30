package command

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/techbeaver/beaver-cli/internal/credential"
	"github.com/techbeaver/beaver-cli/internal/sandboxrules"
)

const newSandboxID = "88888888-7777-6666-5555-444444444444"

func sandboxWith(own, status string) string {
	return `{"id":"` + testSandbox + `","projectId":"` + testProject + `","subscriptionId":"` + testSubID +
		`","name":"box","status":"` + status + `"` + own + `}`
}

const (
	ownFalse = `,"destroyNeedsApproval":false`
	ownTrue  = `,"destroyNeedsApproval":true`
	ownText  = `,"destroyNeedsApproval":"false"`
)

// swapAPI is a fake sandbox API for destroy and recreate. Every field is a knob a test turns.
type swapAPI struct {
	get      func(n int) string // the sandbox read, n counts reads of the sandbox
	sub      func(w http.ResponseWriter)
	del      func(w http.ResponseWriter, r *http.Request)
	create   func(w http.ResponseWriter, r *http.Request)
	gets     atomic.Int32
	approved bool
}

func monthlySub(w http.ResponseWriter) {
	sbOK(w, `{"id":"`+testSubID+`","status":"active","billingMode":"monthly"}`)
}

func newSwapAPI(t *testing.T, a *swapAPI) *sbServer {
	t.Helper()
	if a.get == nil {
		a.get = func(int) string { return sandboxWith(ownFalse, "running") }
	}
	if a.sub == nil {
		a.sub = monthlySub
	}
	if a.del == nil {
		a.del = func(w http.ResponseWriter, _ *http.Request) { sbOK(w, `{"id":"`+testSandbox+`","status":"destroyed"}`) }
	}
	if a.create == nil {
		a.create = func(w http.ResponseWriter, _ *http.Request) {
			sbOK(w, `{"id":"`+newSandboxID+`","name":"box","status":"running"}`)
		}
	}
	return newSBServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1")
		switch {
		case r.Method == "POST" && p == "/mcp/confirmations":
			w.WriteHeader(201)
			sbOK(w, `{"id":"conf-1","status":"pending","approvalUrl":"https://techbeaver.io/portal/confirm/abc"}`)
		case strings.HasPrefix(p, "/mcp/confirmations/"):
			if a.approved {
				sbOK(w, `{"id":"conf-1","status":"approved","confirmationToken":"tok-1"}`)
				return
			}
			sbOK(w, `{"id":"conf-1","status":"pending"}`)
		case r.Method == "GET" && p == "/sandbox/subscriptions/"+testSubID:
			a.sub(w)
		case r.Method == "GET" && p == "/sandbox/sandboxes/"+testSandbox:
			n := int(a.gets.Add(1))
			sbOK(w, a.get(n))
		case r.Method == "DELETE" && p == "/sandbox/sandboxes/"+testSandbox:
			a.del(w, r)
		case r.Method == "POST" && p == "/sandbox/sandboxes":
			a.create(w, r)
		default:
			sbFail(w, 404, "", "unexpected "+r.Method+" "+p)
		}
	})
}

func count(reqs []sbRequest, method, path string) int {
	n := 0
	for _, r := range reqs {
		if r.method == method && r.path == path {
			n++
		}
	}
	return n
}

func fastSwap(t *testing.T) {
	t.Helper()
	fastBackoff(t)
	w, p := recreateSlotWait, recreatePollEvery
	recreateSlotWait, recreatePollEvery = 80*time.Millisecond, time.Millisecond
	t.Cleanup(func() { recreateSlotWait, recreatePollEvery = w, p })
}

var swapFailures = []struct {
	name         string
	status       int
	code, detail string
}{
	{"403", 403, "forbidden", "not allowed"},
	{"409", 409, "no_free_slot", "no slot"},
	{"429", 429, "rate_limited", "slow down"},
	{"500", 500, "", "boom"},
	{"503", 503, "", "down"},
}

// ---- destroy ----

func TestDestroyOfOwnSandboxSendsOneDirectDeleteWithNoApproval(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{})
	out, _, err := sbRun(t, api, "sandbox", "destroy", testSandbox, "--yes")
	if err != nil {
		t.Fatal(err)
	}
	reqs := api.requests()
	if count(reqs, "DELETE", "/sandbox/sandboxes/"+testSandbox) != 1 || count(reqs, "POST", "/mcp/confirmations") != 0 {
		t.Fatalf("want one direct DELETE and no confirmation: %+v", reqs)
	}
	for _, r := range reqs {
		if r.method == "DELETE" && (r.confirm != "" || r.body != "") {
			t.Fatalf("the direct DELETE carries a token or body: %+v", r)
		}
	}
	if !strings.Contains(out, "destroyed") {
		t.Fatalf("output %q", out)
	}
}

func TestDestroyKeepsTheApprovalFlowUnlessTheAnswerIsExactlyFalse(t *testing.T) {
	for name, own := range map[string]string{"absent": "", "true": ownTrue, "string false": ownText, "null": `,"destroyNeedsApproval":null`} {
		t.Run(name, func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{
				get: func(int) string { return sandboxWith(own, "running") },
				del: func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Confirmation-Token") == "" {
						sbFail(w, 428, "confirmation_required", "needs approval")
						return
					}
					sbOK(w, `{"id":"`+testSandbox+`","status":"destroyed"}`)
				},
			})
			_, errText, err := sbRun(t, api, "sandbox", "destroy", testSandbox, "--yes")
			if err == nil || !strings.Contains(errText, "portal/confirm/abc") {
				t.Fatalf("want the approval link, got err=%v\n%s", err, errText)
			}
			if count(api.requests(), "DELETE", "/sandbox/sandboxes/"+testSandbox) != 0 {
				t.Fatal("a DELETE went out before approval")
			}
		})
	}
}

func TestDestroyOf428FallsBackToApprovalAndAsksTheLocalPromptOnce(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{approved: true, del: func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Confirmation-Token") == "" {
			sbFail(w, 428, "confirmation_required", "needs approval")
			return
		}
		sbOK(w, `{"id":"`+testSandbox+`","status":"destroyed"}`)
	}})
	env, out, errBuf := newTestEnv(t, api.URL)
	env.IsTTY = true
	env.In = strings.NewReader(testSandbox + "\n")
	if err := run(t, env, "sandbox", "destroy", testSandbox, "--wait", "5s"); err != nil {
		t.Fatalf("%v\n%s", err, errBuf.String())
	}
	if n := strings.Count(errBuf.String(), "Type the name to continue"); n != 1 {
		t.Fatalf("the local prompt ran %d times, want 1:\n%s", n, errBuf.String())
	}
	reqs := api.requests()
	if count(reqs, "DELETE", "/sandbox/sandboxes/"+testSandbox) != 2 || count(reqs, "POST", "/mcp/confirmations") != 1 {
		t.Fatalf("want a direct DELETE, then a registration, then a replay: %+v", reqs)
	}
	var tokens []string
	for _, r := range reqs {
		if r.method == "DELETE" {
			tokens = append(tokens, r.confirm)
		}
	}
	if tokens[0] != "" || tokens[1] != "tok-1" || !strings.Contains(out.String(), "destroyed") {
		t.Fatalf("tokens %v out %q", tokens, out.String())
	}
}

func TestDestroyOfOwnSandboxStillAsksTheLocalPromptAndHonoursNo(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{})
	env, _, _ := newTestEnv(t, api.URL)
	env.IsTTY = true
	env.In = strings.NewReader("wrong\n")
	if err := run(t, env, "sandbox", "destroy", testSandbox); err == nil {
		t.Fatal("a wrong answer must cancel")
	}
	if count(api.requests(), "DELETE", "/sandbox/sandboxes/"+testSandbox) != 0 {
		t.Fatal("cancelled but the DELETE went out")
	}
}

func TestDestroyOfOwnSandboxReportsOtherFailuresWithoutEscalating(t *testing.T) {
	fastBackoff(t)
	for _, fc := range swapFailures {
		t.Run(fc.name, func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{del: func(w http.ResponseWriter, _ *http.Request) { sbFail(w, fc.status, fc.code, fc.detail) }})
			_, _, err := sbRun(t, api, "sandbox", "destroy", testSandbox, "--yes")
			if err == nil {
				t.Fatal("a refused destroy must fail")
			}
			reqs := api.requests()
			if count(reqs, "POST", "/mcp/confirmations") != 0 {
				t.Fatal("a failure that is not 428 must never start an approval")
			}
			if count(reqs, "DELETE", "/sandbox/sandboxes/"+testSandbox) != 1 {
				t.Fatalf("DELETE must be sent once, never retried blindly: %+v", reqs)
			}
		})
	}
}

func TestDestroyOfOwnSandboxWithAnUnreadableAnswerStillSucceedsOrFailsCleanly(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{get: func(int) string { return `"not an object"` }})
	if _, _, err := sbRun(t, api, "sandbox", "destroy", testSandbox, "--yes"); err == nil {
		t.Fatal("an unreadable sandbox read must not go on to destroy")
	}
	if count(api.requests(), "DELETE", "/sandbox/sandboxes/"+testSandbox) != 0 {
		t.Fatal("destroyed on an unreadable read")
	}
}

// ---- recreate ----

func TestRecreateDestroysThenCreatesOnTheSameSubscriptionWithTheDerivedKey(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{})
	out, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes", "--idempotency-key", "k1")
	if err != nil {
		t.Fatal(err)
	}
	reqs := api.requests()
	var order []string
	for _, r := range reqs {
		order = append(order, r.method+" "+r.path)
	}
	want := []string{"GET /sandbox/sandboxes/" + testSandbox, "GET /sandbox/subscriptions/" + testSubID,
		"DELETE /sandbox/sandboxes/" + testSandbox, "POST /sandbox/sandboxes"}
	if strings.Join(order, "|") != strings.Join(want, "|") {
		t.Fatalf("order %v", order)
	}
	del, post := reqs[2], reqs[3]
	if del.confirm != "" || del.body != "" {
		t.Fatalf("the destroy must carry no token: %+v", del)
	}
	if post.idem != "k1:"+testSandbox {
		t.Fatalf("create key %q", post.idem)
	}
	b := decodeBody(t, post.body)
	if b["projectId"] != testProject || b["name"] != "box" || b["subscriptionId"] != testSubID {
		t.Fatalf("create body %s", post.body)
	}
	if !strings.Contains(out, newSandboxID) {
		t.Fatalf("the new sandbox must be printed: %q", out)
	}
}

func TestRecreateRefusesASandboxThisSignInDidNotCreateAndTouchesNothing(t *testing.T) {
	for name, own := range map[string]string{"absent": "", "true": ownTrue, "string": ownText} {
		t.Run(name, func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{get: func(int) string { return sandboxWith(own, "running") }})
			_, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes")
			if err == nil || !strings.Contains(err.Error(), "beaver sandbox destroy") || !strings.Contains(err.Error(), "nothing was destroyed") {
				t.Fatalf("got %v", err)
			}
			if reqs := api.requests(); len(reqs) != 1 || reqs[0].method != "GET" {
				t.Fatalf("only the read may happen: %+v", reqs)
			}
		})
	}
}

func TestRecreateInputBoundaries(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{})
	if _, _, err := sbRun(t, api, "sandbox", "recreate", "x"); err == nil {
		t.Fatal("a non-uuid id must fail")
	}
	if _, _, err := sbRun(t, api, "sandbox", "recreate"); err == nil {
		t.Fatal("a missing id must fail")
	}
	if len(api.requests()) != 0 {
		t.Fatal("bad input must not reach the network")
	}
	nf := newSBServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sbFail(w, 404, "", "Sandbox not found") })
	if _, _, err := sbRun(t, nf, "sandbox", "recreate", testSandbox, "--yes"); err == nil || len(nf.requests()) != 1 {
		t.Fatalf("an unknown sandbox stops at the read: %v %d", err, len(nf.requests()))
	}
	missing := newSwapAPI(t, &swapAPI{get: func(int) string {
		return `{"id":"` + testSandbox + `","status":"running","destroyNeedsApproval":false}`
	}})
	if _, _, err := sbRun(t, missing, "sandbox", "recreate", testSandbox, "--yes"); err == nil || len(missing.requests()) != 1 {
		t.Fatalf("a sandbox with no project, name or subscription must not be destroyed: %v", err)
	}
}

func TestRecreateRefusesBeforeDestroyingWhenTheCreateCannotWork(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter){
		"subscription 500":     func(w http.ResponseWriter) { sbFail(w, 500, "", "boom") },
		"subscription 503":     func(w http.ResponseWriter) { sbFail(w, 503, "", "down") },
		"subscription 403":     func(w http.ResponseWriter) { sbFail(w, 403, "forbidden", "no") },
		"subscription 404":     func(w http.ResponseWriter) { sbFail(w, 404, "", "gone") },
		"subscription garbage": func(w http.ResponseWriter) { sbOK(w, `"x"`) },
		"inactive":             func(w http.ResponseWriter) { sbOK(w, `{"status":"cancelled","billingMode":"monthly"}`) },
		"status missing":       func(w http.ResponseWriter) { sbOK(w, `{"billingMode":"monthly"}`) },
		"hourly without spend": func(w http.ResponseWriter) { sbOK(w, `{"status":"active","billingMode":"hourly"}`) },
	}
	fastBackoff(t)
	for name, sub := range cases {
		t.Run(name, func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{sub: sub})
			_, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes")
			if err == nil || !strings.Contains(err.Error(), "nothing was destroyed") {
				t.Fatalf("got %v", err)
			}
			for _, r := range api.requests() {
				if r.method == "DELETE" || r.method == "POST" {
					t.Fatalf("%s went out before the subscription check passed", r.method)
				}
			}
		})
	}
}

func TestRecreateOnAByTheHourSubscriptionNeedsTheSpendScopeAndWorksWithIt(t *testing.T) {
	hourly := func(w http.ResponseWriter) { sbOK(w, `{"status":"active","billingMode":"hourly"}`) }
	api := newSwapAPI(t, &swapAPI{sub: hourly})
	env, _, _ := newTestEnv(t, api.URL)
	if err := env.Store.Save("default", &credential.Token{AccessToken: "btk_test", Host: api.URL, Scopes: []string{"sandbox:read", "billing:spend"}}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, env, "sandbox", "recreate", testSandbox, "--yes"); err != nil {
		t.Fatal(err)
	}
	if count(api.requests(), "POST", "/sandbox/sandboxes") != 1 {
		t.Fatal("the create was not sent")
	}
	other := newSwapAPI(t, &swapAPI{sub: hourly})
	env2, _, _ := newTestEnv(t, other.URL)
	if err := env2.Store.Save("default", &credential.Token{AccessToken: "btk_test", Host: other.URL, Scopes: []string{"sandbox:read", "sandbox:destroy"}}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, env2, "sandbox", "recreate", testSandbox, "--yes"); err == nil || count(other.requests(), "DELETE", "/sandbox/sandboxes/"+testSandbox) != 0 {
		t.Fatalf("without billing:spend nothing may be destroyed: %v", err)
	}
}

func TestRecreateRetriedAfterTheDestroyOnlyCreatesWithTheSameKey(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{get: func(int) string { return sandboxWith(ownFalse, "destroyed") }})
	if _, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes", "--idempotency-key", "k1"); err != nil {
		t.Fatal(err)
	}
	reqs := api.requests()
	if count(reqs, "DELETE", "/sandbox/sandboxes/"+testSandbox) != 0 || count(reqs, "GET", "/sandbox/subscriptions/"+testSubID) != 0 {
		t.Fatalf("an already destroyed sandbox is only re-created: %+v", reqs)
	}
	if post := reqs[len(reqs)-1]; post.method != "POST" || post.idem != "k1:"+testSandbox {
		t.Fatalf("%+v", post)
	}
	bare := newSwapAPI(t, &swapAPI{get: func(int) string { return `{"id":"` + testSandbox + `","status":"destroyed"}` }})
	if _, _, err := sbRun(t, bare, "sandbox", "recreate", testSandbox, "--yes"); err == nil || len(bare.requests()) != 1 {
		t.Fatalf("a destroyed sandbox with no details cannot be re-created: %v", err)
	}
}

func TestRecreateCreateKeyIsCutToTheLimitKeepingTheID(t *testing.T) {
	for _, n := range []int{0, 1, 254 - len(testSandbox), 255 - len(testSandbox) - 1, 255 - len(testSandbox), 300, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{})
			key := strings.Repeat("k", n)
			args := []string{"sandbox", "recreate", testSandbox, "--yes"}
			if n > 0 {
				args = append(args, "--idempotency-key", key)
			}
			if _, _, err := sbRun(t, api, args...); err != nil {
				t.Fatal(err)
			}
			reqs := api.requests()
			idem := reqs[len(reqs)-1].idem
			if len(idem) > 255 || !strings.HasSuffix(idem, ":"+testSandbox) {
				t.Fatalf("key %q (%d)", idem, len(idem))
			}
			if n == 0 && !strings.HasPrefix(idem, "cli-") {
				t.Fatalf("a generated key is expected when none is given: %q", idem)
			}
		})
	}
}

func TestRecreateNeverReportsADeadOrSameSandboxAsTheReplacement(t *testing.T) {
	answers := map[string]string{
		"empty id":   `{"id":"","status":"running"}`,
		"no id":      `{"status":"running"}`,
		"same id":    `{"id":"` + testSandbox + `","status":"running"}`,
		"destroyed":  `{"id":"` + newSandboxID + `","status":"destroyed"}`,
		"not object": `"x"`,
		"numeric id": `{"id":7,"status":"running"}`,
	}
	for name, ans := range answers {
		t.Run(name, func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{create: func(w http.ResponseWriter, _ *http.Request) { sbOK(w, ans) }})
			out, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes")
			if err == nil || !strings.Contains(err.Error(), "NOT created") || !strings.Contains(err.Error(), "gone") {
				t.Fatalf("got %v", err)
			}
			if strings.Contains(out, newSandboxID) {
				t.Fatalf("a dead replacement was printed as the new sandbox: %q", out)
			}
		})
	}
}

func TestRecreateStopsCleanWhenTheAPIStillWantsApproval(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{del: func(w http.ResponseWriter, _ *http.Request) {
		sbFail(w, 428, "confirmation_required", "needs approval")
	}})
	_, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes")
	if err == nil || !strings.Contains(err.Error(), "nothing was destroyed") {
		t.Fatalf("got %v", err)
	}
	reqs := api.requests()
	if count(reqs, "POST", "/sandbox/sandboxes") != 0 || count(reqs, "POST", "/mcp/confirmations") != 0 {
		t.Fatalf("no create and no approval request may follow: %+v", reqs)
	}
}

func TestRecreateWhoseDestroyFailsCreatesNothing(t *testing.T) {
	fastBackoff(t)
	for _, fc := range swapFailures {
		t.Run(fc.name, func(t *testing.T) {
			api := newSwapAPI(t, &swapAPI{del: func(w http.ResponseWriter, _ *http.Request) { sbFail(w, fc.status, fc.code, fc.detail) }})
			_, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes", "--idempotency-key", "k9")
			if err == nil || !strings.Contains(err.Error(), "k9") {
				t.Fatalf("the error must name the key to retry with: %v", err)
			}
			if count(api.requests(), "POST", "/sandbox/sandboxes") != 0 {
				t.Fatal("a create followed a failed destroy")
			}
		})
	}
}

func TestRecreateReportsAFailedCreateAsGoneButNotRecreated(t *testing.T) {
	fastBackoff(t)
	for _, fc := range swapFailures {
		t.Run(fc.name, func(t *testing.T) {
			var posts atomic.Int32
			api := newSwapAPI(t, &swapAPI{create: func(w http.ResponseWriter, _ *http.Request) {
				posts.Add(1)
				sbFail(w, fc.status, fc.code, fc.detail)
			}})
			out, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes", "--idempotency-key", "k7")
			if err == nil {
				t.Fatal("a failed create after a destroy must exit non-zero")
			}
			for _, want := range []string{"destroyed", "NOT created", "gone", "no new one exists", "k7"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("message lacks %q: %v", want, err)
				}
			}
			if out != "" || posts.Load() == 0 {
				t.Fatalf("out %q posts %d", out, posts.Load())
			}
		})
	}
}

func TestRecreateWaitsBoundedForTheOldSlotToBeFree(t *testing.T) {
	fastSwap(t)
	slow := `{"id":"` + testSandbox + `","status":"destroying"}`
	t.Run("becomes free", func(t *testing.T) {
		api := newSwapAPI(t, &swapAPI{
			del: func(w http.ResponseWriter, _ *http.Request) { sbOK(w, slow) },
			get: func(n int) string {
				if n <= 3 {
					return sandboxWith(ownFalse, "running")
				}
				return sandboxWith(ownFalse, "destroyed")
			},
		})
		if _, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes"); err != nil {
			t.Fatal(err)
		}
		if count(api.requests(), "POST", "/sandbox/sandboxes") != 1 {
			t.Fatal("no create after the slot freed")
		}
	})
	t.Run("never free", func(t *testing.T) {
		api := newSwapAPI(t, &swapAPI{del: func(w http.ResponseWriter, _ *http.Request) { sbOK(w, slow) },
			get: func(int) string { return sandboxWith(ownFalse, "destroying") }})
		_, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes")
		if err == nil || !strings.Contains(err.Error(), "slot was not free") || count(api.requests(), "POST", "/sandbox/sandboxes") != 0 {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("destroy failed", func(t *testing.T) {
		api := newSwapAPI(t, &swapAPI{del: func(w http.ResponseWriter, _ *http.Request) { sbOK(w, slow) },
			get: func(n int) string {
				if n == 1 {
					return sandboxWith(ownFalse, "running")
				}
				return sandboxWith(ownFalse, "destroy_failed")
			}})
		_, _, err := sbRun(t, api, "sandbox", "recreate", testSandbox, "--yes")
		if err == nil || !strings.Contains(err.Error(), "did not finish") || count(api.requests(), "POST", "/sandbox/sandboxes") != 0 {
			t.Fatalf("got %v", err)
		}
	})
}

func TestRecreateAsksTheLocalPromptBeforeDestroyingAndYesSkipsIt(t *testing.T) {
	api := newSwapAPI(t, &swapAPI{})
	env, _, errBuf := newTestEnv(t, api.URL)
	env.IsTTY = true
	env.In = strings.NewReader("nope\n")
	if err := run(t, env, "sandbox", "recreate", testSandbox); err == nil {
		t.Fatal("a wrong answer must cancel")
	}
	if !strings.Contains(errBuf.String(), "Type the name to continue") || count(api.requests(), "DELETE", "/sandbox/sandboxes/"+testSandbox) != 0 {
		t.Fatalf("prompt missing or destroyed anyway:\n%s", errBuf.String())
	}
	env2, _, errBuf2 := newTestEnv(t, api.URL)
	env2.IsTTY = true
	env2.In = strings.NewReader("")
	if err := run(t, env2, "sandbox", "recreate", testSandbox, "--yes"); err != nil || strings.Contains(errBuf2.String(), "Type the name") {
		t.Fatalf("--yes must skip the prompt: %v", err)
	}
}

func TestRecreateRunsConcurrentlyWithoutSharedState(t *testing.T) {
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			api := newSwapAPI(t, &swapAPI{})
			env, _, _ := newTestEnv(t, api.URL)
			root := NewRoot(env)
			root.SetArgs([]string{"sandbox", "recreate", testSandbox, "--yes", "--idempotency-key", "kc"})
			root.SetOut(env.Out)
			root.SetErr(env.Err)
			if err := root.Execute(); err != nil {
				errs <- err
				return
			}
			if reqs := api.requests(); reqs[len(reqs)-1].idem != "kc:"+testSandbox {
				errs <- fmt.Errorf("key %q", reqs[len(reqs)-1].idem)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestRecreateKeyHelperBoundaries(t *testing.T) {
	id := testSandbox
	if got := sandboxrules.RecreateCreateKey("  k  ", id); got != "k:"+id {
		t.Fatalf("%q", got)
	}
	if got := sandboxrules.RecreateCreateKey("", id); got != ":"+id {
		t.Fatalf("%q", got)
	}
	room := 255 - len(id) - 1
	if got := sandboxrules.RecreateCreateKey(strings.Repeat("k", room), id); len(got) != 255 {
		t.Fatalf("exactly at the limit must be kept whole: %d", len(got))
	}
	if got := sandboxrules.RecreateCreateKey(strings.Repeat("k", room+1), id); len(got) != 255 || !strings.HasSuffix(got, ":"+id) {
		t.Fatalf("one over must be cut by one: %d", len(got))
	}
	multi := strings.Repeat("é", 200)
	got := sandboxrules.RecreateCreateKey(multi, id)
	if len(got) > 255 || !strings.HasSuffix(got, ":"+id) || strings.ContainsRune(got, '�') {
		t.Fatalf("a cut must not split a character: %d", len(got))
	}
}
