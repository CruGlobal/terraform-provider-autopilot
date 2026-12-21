package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CruGlobal/terraform-provider-autopilot/internal/autopilottest"
	"github.com/CruGlobal/terraform-provider-autopilot/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const appRes = "autopilot_app.test"

// envAccRepos optionally names repositories (comma-separated owner/name) the
// live AutoPilot lets an app own. A test AutoPilot limits the repositories an
// app may own (and its tasks may reach), so live tests can't make up their
// own. Without it, the app tests run live without repositories.
const envAccRepos = "AUTOPILOT_ACC_REPOS"

// liveRepos returns the repositories a live app may own, or n made-up ones
// for the fake. ok is false when a live run has fewer than n.
func (e *testEnv) liveRepos(n int) (repos []string, ok bool) {
	if !e.live() {
		for i := range n {
			repos = append(repos, fmt.Sprintf("example-org/repo-%d-%s", i, acctest.RandStringFromCharSet(6, acctest.CharSetAlphaNum)))
		}
		return repos, true
	}
	for _, r := range strings.Split(os.Getenv(envAccRepos), ",") {
		if r = strings.TrimSpace(r); r != "" {
			repos = append(repos, r)
		}
	}
	if len(repos) < n {
		return nil, false
	}
	return repos[:n], true
}

func appConfig(env *testEnv, name, body string) string {
	return env.providerConfig() + fmt.Sprintf(`
resource "autopilot_app" "test" {
  name = %q
%s
}
`, name, body)
}

// hcl renders a list of strings as an HCL list.
func hcl(values ...string) string {
	quoted := make([]string, 0, len(values))
	for _, v := range values {
		quoted = append(quoted, fmt.Sprintf("%q", v))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func randLogin() string { return randName() + "@example.com" }

// checkAppsGone verifies after the destroy that no app in the prior state can
// still be read.
func checkAppsGone(t *testing.T, env *testEnv) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		c := env.apiClient(t)
		for _, rs := range s.RootModule().Resources {
			if rs.Type != "autopilot_app" {
				continue
			}
			name := rs.Primary.Attributes["name"]
			_, err := c.GetApp(context.Background(), name)
			if err == nil {
				return fmt.Errorf("app %q still exists", name)
			}
			if !client.IsNotFound(err) {
				return err
			}
		}
		return nil
	}
}

func TestApp_basicLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	tracker, monitor := randName(), randName()
	devA, devB := randLogin(), randLogin()
	// A live AutoPilot limits the repositories an app may own; without a
	// repository to use, the app is tested without one.
	reposLine := ""
	repos, haveRepos := env.liveRepos(1)
	if haveRepos {
		reposLine = "  repos = " + hcl(repos...)
	}
	path := "/v1/admin/apps/" + name
	first := fmt.Sprintf(`%s
  accepts = [
    { sender = %q, kinds = ["implement-work-item", "review-pr"], can_decide = true },
    { sender = %q, kinds = ["fix-error"] },
  ]
  developers = %s`, reposLine, tracker, monitor, hcl(devA, devB))
	second := fmt.Sprintf(`%s
  accepts = [
    { sender = %q, kinds = ["implement-work-item", "review-pr"], can_decide = true },
    { sender = %q, kinds = ["fix-error", "research"] },
  ]`, reposLine, tracker, monitor)

	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, first),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "name", name),
					resource.TestCheckResourceAttr(appRes, "accepts.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": tracker, "kinds.#": "2", "can_decide": "true",
					}),
					// can_decide defaults to false.
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": monitor, "kinds.#": "1", "can_decide": "false",
					}),
					resource.TestCheckResourceAttr(appRes, "developers.#", "2"),
					resource.TestCheckTypeSetElemAttr(appRes, "developers.*", devA),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(s *terraform.State) error {
						if haveRepos {
							return resource.TestCheckTypeSetElemAttr(appRes, "repos.*", repos[0])(s)
						}
						return resource.TestCheckNoResourceAttr(appRes, "repos.#")(s)
					},
				),
			},
			{
				Config: appConfig(env, name, first),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Removing developers from the configuration empties them.
				Config: appConfig(env, name, second),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{"sender": monitor, "kinds.#": "2"}),
					resource.TestCheckNoResourceAttr(appRes, "developers.#"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 1 {
							return fmt.Errorf("%d changes, want 1", len(patches))
						}
						if h := patches[0].Header.Get("If-Match"); h != `"1"` {
							return fmt.Errorf("If-Match = %q", h)
						}
						body := requestBody(t, patches[0])
						if got := keysOf(body); !slices.Equal(got, []string{"accepts", "developers"}) {
							return fmt.Errorf("the change sent %v; it should send only what changed", got)
						}
						if devs, _ := body["developers"].([]any); devs == nil || len(devs) != 0 {
							return fmt.Errorf("removed developers were sent as %v, want []", body["developers"])
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, second),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// An app with only a name sends only its name; the lists are null in state
// although AutoPilot answers [] for them, so nothing shows as a change.
func TestApp_onlyName(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "repos.#"),
					resource.TestCheckNoResourceAttr(appRes, "accepts.#"),
					resource.TestCheckNoResourceAttr(appRes, "developers.#"),
					resource.TestCheckNoResourceAttr(appRes, "github_logins.#"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
						if got := keysOf(requestBody(t, post)); !slices.Equal(got, []string{"name"}) {
							return fmt.Errorf("the create sent %v, want only the name", got)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// Removing every argument empties the app: an app without accepts accepts
// no sender.
func TestApp_removingArgumentsEmptiesThem(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, dev := randName(), randLogin()
	repos, _ := env.liveRepos(2)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, fmt.Sprintf(`
  repos         = %s
  accepts       = [{ sender = %q, kinds = ["research"] }]
  developers    = [%q]
  github_logins = [{ login = "someone-gh", developer = %q }]`, hcl(repos...), randName(), dev, dev)),
			},
			{
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "repos.#"),
					resource.TestCheckNoResourceAttr(appRes, "accepts.#"),
					resource.TestCheckNoResourceAttr(appRes, "github_logins.#"),
					func(*terraform.State) error {
						v, _ := env.fake.App(name)
						if len(v.Repos)+len(v.Accepts)+len(v.Developers)+len(v.GitHubLogins) != 0 {
							return fmt.Errorf("AutoPilot still holds %+v", v)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// can_decide is sent only when true: false is AutoPilot's default, and an
// entry whose kinds lack review-pr never carries it.
func TestApp_canDecideSentOnlyWhenTrue(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, fmt.Sprintf(`
  accepts = [
    { sender = %q, kinds = ["research"], can_decide = false },
    { sender = %q, kinds = ["review-pr"], can_decide = true },
  ]`, "aaa-"+randName(), "zzz-"+randName())),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					accepts, _ := requestBody(t, post)["accepts"].([]any)
					if len(accepts) != 2 {
						return fmt.Errorf("accepts = %v", accepts)
					}
					first, _ := accepts[0].(map[string]any)
					second, _ := accepts[1].(map[string]any)
					if _, ok := first["can_decide"]; ok {
						return fmt.Errorf("can_decide false was sent")
					}
					if second["can_decide"] != true {
						return fmt.Errorf("can_decide true was not sent")
					}
					return nil
				},
			},
		},
	})
}

// can_auto_merge is sent only when true, as can_decide is, so an AutoPilot
// that predates it still takes an entry that leaves it off.
func TestApp_canAutoMergeSentOnlyWhenTrue(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, fmt.Sprintf(`
  accepts = [
    { sender = %q, kinds = ["implement-work-item"], can_auto_merge = false },
    { sender = %q, kinds = ["implement-work-item", "fix-error"], can_auto_merge = true },
  ]`, "aaa-"+randName(), "zzz-"+randName())),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					accepts, _ := requestBody(t, post)["accepts"].([]any)
					if len(accepts) != 2 {
						return fmt.Errorf("accepts = %v", accepts)
					}
					first, _ := accepts[0].(map[string]any)
					second, _ := accepts[1].(map[string]any)
					if _, ok := first["can_auto_merge"]; ok {
						return fmt.Errorf("can_auto_merge false was sent")
					}
					if second["can_auto_merge"] != true {
						return fmt.Errorf("can_auto_merge true was not sent")
					}
					return nil
				},
			},
		},
	})
}

// can_auto_merge is off unless set, is kept when set, and can be turned off
// again.
func TestApp_canAutoMergeLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name, tracker, monitor := randName(), randName(), randName()
	config := func(on bool) string {
		return appConfig(env, name, fmt.Sprintf(`
  accepts = [
    { sender = %q, kinds = ["implement-work-item", "research"], can_auto_merge = %t },
    { sender = %q, kinds = ["fix-error"] },
  ]`, tracker, on, monitor))
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": tracker, "can_auto_merge": "true", "can_decide": "false",
					}),
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": monitor, "kinds.#": "1", "can_decide": "false",
					}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					// Left out, it is off at AutoPilot.
					func(*terraform.State) error {
						return env.checkAutoMerge(t, name, map[string]bool{tracker: true, monitor: false})
					},
				),
			},
			{
				Config: config(false),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": tracker, "can_auto_merge": "false",
					}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						return env.checkAutoMerge(t, name, map[string]bool{tracker: false, monitor: false})
					},
				),
			},
		},
	})
}

// checkAutoMerge reads the app from AutoPilot, the fake or a live one, and
// checks each sender's can_auto_merge there.
func (env *testEnv) checkAutoMerge(t *testing.T, name string, want map[string]bool) error {
	app, err := env.apiClient(t).GetApp(context.Background(), name)
	if err != nil {
		return err
	}
	for _, a := range app.Accepts {
		if on, ok := want[a.Sender]; ok && a.CanAutoMerge != on {
			return fmt.Errorf("%s: can_auto_merge = %v at AutoPilot, want %v", a.Sender, a.CanAutoMerge, on)
		}
	}
	return nil
}

// can_decide_own_pr is sent only when true, as can_auto_merge is, so an
// AutoPilot that predates it still takes an entry that leaves it off.
func TestApp_canDecideOwnPRSentOnlyWhenTrue(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `
  accepts = [
    { sender = "autopilot-github", kinds = ["review-pr"], can_decide = true, can_decide_own_pr = false },
    { sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = true, can_decide_own_pr = true },
  ]`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					accepts, _ := requestBody(t, post)["accepts"].([]any)
					if len(accepts) != 2 {
						return fmt.Errorf("accepts = %v", accepts)
					}
					first, _ := accepts[0].(map[string]any)
					second, _ := accepts[1].(map[string]any)
					if _, ok := first["can_decide_own_pr"]; ok {
						return fmt.Errorf("can_decide_own_pr false was sent")
					}
					if first["can_decide"] != true {
						return fmt.Errorf("can_decide true was not sent for autopilot-github")
					}
					if second["can_decide_own_pr"] != true {
						return fmt.Errorf("can_decide_own_pr true was not sent")
					}
					return nil
				},
			},
		},
	})
}

// can_decide_own_pr is off unless set, is kept when set, and is turned off
// again by false or by leaving it out. A review from GitHub may decide.
func TestApp_canDecideOwnPRLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(ownPR string) string {
		return appConfig(env, name, fmt.Sprintf(`
  accepts = [
    { sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = true%s },
    { sender = "autopilot-github", kinds = ["review-pr"], can_decide = true },
  ]`, ownPR))
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(", can_decide_own_pr = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": "autopilot-mcp", "can_decide": "true", "can_decide_own_pr": "true",
					}),
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": "autopilot-github", "can_decide": "true",
					}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					// Left out, it is off at AutoPilot.
					func(*terraform.State) error {
						return env.checkOwnPR(t, name, map[string]bool{"autopilot-mcp": true, "autopilot-github": false})
					},
				),
			},
			{
				Config: config(", can_decide_own_pr = false"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": "autopilot-mcp", "can_decide": "true", "can_decide_own_pr": "false",
					}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						return env.checkOwnPR(t, name, map[string]bool{"autopilot-mcp": false, "autopilot-github": false})
					},
				),
			},
			{
				Config: config(", can_decide_own_pr = true"),
				Check: func(*terraform.State) error {
					return env.checkOwnPR(t, name, map[string]bool{"autopilot-mcp": true})
				},
			},
			{
				// Taken out of the configuration, it is turned off.
				Config: config(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					return env.checkOwnPR(t, name, map[string]bool{"autopilot-mcp": false, "autopilot-github": false})
				},
			},
		},
	})
}

// checkOwnPR reads the app from AutoPilot, the fake or a live one, and checks
// each sender's can_decide_own_pr there.
func (env *testEnv) checkOwnPR(t *testing.T, name string, want map[string]bool) error {
	app, err := env.apiClient(t).GetApp(context.Background(), name)
	if err != nil {
		return err
	}
	for _, a := range app.Accepts {
		if on, ok := want[a.Sender]; ok && a.CanDecideOwnPR != on {
			return fmt.Errorf("%s: can_decide_own_pr = %v at AutoPilot, want %v", a.Sender, a.CanDecideOwnPR, on)
		}
	}
	return nil
}

// approve_up_to is sent only when set, so an AutoPilot that predates it
// still takes an entry that leaves it out.
func TestApp_approveUpToSentOnlyWhenSet(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `
  accepts = [
    { sender = "autopilot-github", kinds = ["review-pr"], can_decide = true, approve_up_to = "low" },
    { sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = true },
  ]`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					accepts, _ := requestBody(t, post)["accepts"].([]any)
					if len(accepts) != 2 {
						return fmt.Errorf("accepts = %v", accepts)
					}
					first, _ := accepts[0].(map[string]any)
					second, _ := accepts[1].(map[string]any)
					if first["approve_up_to"] != "low" {
						return fmt.Errorf("approve_up_to low was not sent for autopilot-github")
					}
					if _, ok := second["approve_up_to"]; ok {
						return fmt.Errorf("approve_up_to was sent for an entry that leaves it out")
					}
					return nil
				},
			},
		},
	})
}

// approve_up_to is none unless set, is kept when set, changes with the
// configuration, and is taken away by leaving it out.
func TestApp_approveUpToLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(ceiling string) string {
		return appConfig(env, name, fmt.Sprintf(`
  accepts = [
    { sender = "autopilot-github", kinds = ["review-pr"], can_decide = true%s },
    { sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = true },
  ]`, ceiling))
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(`, approve_up_to = "low"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": "autopilot-github", "can_decide": "true", "approve_up_to": "low",
					}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					// Left out, there is none at AutoPilot.
					func(*terraform.State) error {
						return env.checkCeiling(t, name, map[string]string{"autopilot-github": "low", "autopilot-mcp": ""})
					},
				),
			},
			{
				Config: config(`, approve_up_to = "medium"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "accepts.*", map[string]string{
						"sender": "autopilot-github", "approve_up_to": "medium",
					}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						return env.checkCeiling(t, name, map[string]string{"autopilot-github": "medium"})
					},
				),
			},
			{
				Config: config(`, approve_up_to = "medium"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Taken out of the configuration, the ceiling is taken away.
				Config: config(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "accepts.0.approve_up_to"),
					resource.TestCheckNoResourceAttr(appRes, "accepts.1.approve_up_to"),
					func(*terraform.State) error {
						return env.checkCeiling(t, name, map[string]string{"autopilot-github": "", "autopilot-mcp": ""})
					},
				),
			},
		},
	})
}

// checkCeiling reads the app from AutoPilot, the fake or a live one, and
// checks each sender's approve_up_to there ("" for none).
func (env *testEnv) checkCeiling(t *testing.T, name string, want map[string]string) error {
	app, err := env.apiClient(t).GetApp(context.Background(), name)
	if err != nil {
		return err
	}
	for _, a := range app.Accepts {
		if ceiling, ok := want[a.Sender]; ok && a.ApproveUpTo != ceiling {
			return fmt.Errorf("%s: approve_up_to = %q at AutoPilot, want %q", a.Sender, a.ApproveUpTo, ceiling)
		}
	}
	return nil
}

// Only the three levels are taken, at plan time, before anything is sent.
func TestApp_approveUpToOnlyALevel(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	for _, bad := range []string{"Low", "none", "", "critical"} {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{
					Config: appConfig(env, randName(), fmt.Sprintf(
						`  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"], can_decide = true, approve_up_to = %q }]`, bad)),
					ExpectError: expectErr("value must be one of"),
				},
			},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// approve_up_to with a can_decide not known at plan time waits for it, and
// the apply refuses it once can_decide is known to be false, before anything
// is sent.
func TestApp_approveUpToWithCanDecideNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(decide bool) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "decide" {
  input = %t
}

resource "autopilot_app" "test" {
  name    = %q
  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"], can_decide = terraform_data.decide.output, approve_up_to = "low" }]
}
`, decide, name)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "accepts.0.can_decide", "true"),
					resource.TestCheckResourceAttr(appRes, "accepts.0.approve_up_to", "low"),
				),
			},
			{
				Config:      config(false),
				ExpectError: expectErr("approve_up_to without can_decide"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// A ceiling raised or taken away outside Terraform shows as a change, and the
// apply puts it back.
func TestApp_approveUpToChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	config := appConfig(env, name,
		`  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"], can_decide = true, approve_up_to = "low" }]`)
	for _, outside := range []string{"high", ""} {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.Accepts[0].ApproveUpTo = outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); len(v.Accepts) != 1 || v.Accepts[0].ApproveUpTo != "low" {
							return fmt.Errorf("accepts = %+v, want approve_up_to low again", v.Accepts)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's approve_up_to is read into state, so a configuration that
// sets it plans nothing, and one that leaves it out plans taking it away.
func TestApp_importWithApproveUpTo(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		Accepts: []autopilottest.Accept{
			{Sender: "autopilot-github", Kinds: []string{"review-pr"}, CanDecide: true, ApproveUpTo: "medium"},
		},
	})
	entry := `  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"], can_decide = true%s }]`
	capped := appConfig(env, name, fmt.Sprintf(entry, `, approve_up_to = "medium"`))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             capped,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: capped,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, fmt.Sprintf(entry, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); len(v.Accepts) != 1 || v.Accepts[0].ApproveUpTo != "" || !v.Accepts[0].CanDecide {
						return fmt.Errorf("accepts = %+v, want no ceiling", v.Accepts)
					}
					return nil
				},
			},
		},
	})
}

func TestApp_lostCreateAnswerIsSentAgain(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	diags := runTestRecordingDiagnostics(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, fmt.Sprintf(`  accepts = [{ sender = %q, kinds = ["research"] }]`, randName())),
				Check: func(*terraform.State) error {
					posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
					if len(posts) != 2 || posts[1].Status != http.StatusOK {
						return fmt.Errorf("want a lost create, then a 200 for the same create; got %d creates", len(posts))
					}
					return nil
				},
			},
		},
	})
	if diags.hasWarning("App already existed") {
		t.Error("the provider's own lost create was reported as someone else's app")
	}
}

// An app this create didn't make is not taken over, even with identical
// values: another configuration may manage it. The apply says to import it,
// and changes nothing.
func TestApp_identicalExistingAppIsRefused(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, Developers: []string{"someone@example.com"}})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, `  developers = ["someone@example.com"]`),
				ExpectError: expectErr("An app with this name already exists ... this apply did not make ... terraform import autopilot_app"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 {
		t.Errorf("the existing app was changed: lock_version %d", v.LockVersion)
	}
}

func TestApp_nameTaken(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, Developers: []string{"someone@example.com"}})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, ""),
				ExpectError: expectErr("An app with this name already exists ... terraform import autopilot_app"),
			},
		},
	})
}

func TestApp_repoTaken(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	other := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: other, Repos: []string{"Example-Org/Shared"}})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				// Matched without regard to case.
				Config:      appConfig(env, randName(), `  repos = ["example-org/shared"]`),
				ExpectError: expectErr("Another app owns this repository ... belongs to the app " + other),
			},
		},
	})
}

func TestApp_import(t *testing.T) {
	env := newTestEnv(t)
	name, dev := randName(), randLogin()
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, fmt.Sprintf(`
  accepts       = [{ sender = %q, kinds = ["review-pr"], can_decide = true }]
  developers    = [%q]
  github_logins = [{ login = %q, developer = %q }]`, randName(), dev, randGitHubLogin(), dev)),
			},
			{
				ResourceName:                         appRes,
				ImportState:                          true,
				ImportStateId:                        name,
				ImportStateVerify:                    true,
				ImportStateVerifyIdentifierAttribute: "name",
			},
		},
	})
}

func TestApp_importThenPlanIsEmpty(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, sender := randName(), randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name:    name,
		Repos:   []string{"example-org/billing"},
		Accepts: []autopilottest.Accept{{Sender: sender, Kinds: []string{"fix-error", "research"}}},
	})
	config := appConfig(env, name, fmt.Sprintf(`
  repos   = ["example-org/billing"]
  accepts = [{ sender = %q, kinds = ["research", "fix-error"] }]`, sender))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

func TestApp_staleUpdateIsReportedAndDeleteRereads(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkAppsGone(t, env),
			func(*terraform.State) error {
				deletes := env.fake.RequestsMatching(http.MethodDelete, path)
				if len(deletes) != 2 || deletes[0].Status != http.StatusConflict {
					return fmt.Errorf("want a stale delete, then a delete at the current version; got %d deletes", len(deletes))
				}
				return nil
			},
		),
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, `  developers = ["someone@example.com"]`)},
			{
				PreConfig: func() {
					env.fake.OnNextRequest(http.MethodPatch, path, func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.Repos = []string{"example-org/elsewhere"} })
					})
				},
				Config:      appConfig(env, name, `  developers = ["someone-else@example.com"]`),
				ExpectError: expectErr("changed outside of Terraform ... Nothing was overwritten"),
			},
		},
	})
}

func TestApp_lostChangeAnswerIsRecognised(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, sender := randName(), randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, fmt.Sprintf(`  accepts = [{ sender = %q, kinds = ["research"] }]`, sender))},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, fmt.Sprintf(`  accepts = [{ sender = %q, kinds = ["review-pr"], can_decide = true }]`, sender)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						return nil
					},
				),
			},
		},
	})
}

// A repository added outside Terraform shows as a change, and the apply
// takes it away again.
func TestApp_changedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, `  repos = ["example-org/billing"]`)},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) {
						v.Repos = append(v.Repos, "example-org/payroll")
					})
				},
				Config: appConfig(env, name, `  repos = ["example-org/billing"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); !slices.Equal(v.Repos, []string{"example-org/billing"}) {
						return fmt.Errorf("repos = %v", v.Repos)
					}
					return nil
				},
			},
		},
	})
}

func TestApp_deletedOutsideTerraformIsMadeAgain(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, "")},
			{
				PreConfig: func() { env.fake.RemoveApp(name) },
				Config:    appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

func TestApp_planTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	cases := []struct {
		body string
		want string
	}{
		{`  accepts = [{ sender = "tracker", kinds = ["research"], can_decide = true }]`, "can_decide without review-pr"},
		{`  accepts = [{ sender = "tracker", kinds = ["research"], can_auto_merge = true }]`, "can_auto_merge without a pull request kind"},
		{`  accepts = [{ sender = "tracker", kinds = ["review-pr"], can_auto_merge = true }]`, "can_auto_merge without a pull request kind"},
		{`  accepts = [{ sender = "autopilot-mcp", kinds = ["review-pr"], can_decide_own_pr = true }]`, "can_decide_own_pr without can_decide"},
		{`  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"], can_decide = false, can_decide_own_pr = true }]`,
			"can_decide_own_pr without can_decide"},
		{`  accepts = [{ sender = "tracker", kinds = ["review-pr"], can_decide = true, can_decide_own_pr = true }]`,
			"can_decide_own_pr for a sender not built in"},
		{`  accepts = [
    { sender = "tracker", kinds = ["research"] },
    { sender = "tracker", kinds = ["fix-error"] },
  ]`, "Sender accepted twice"},
		{`  accepts = [{ sender = "tracker", kinds = [] }]`, "at least 1"},
		{`  accepts = [{ sender = "Tracker", kinds = ["research"] }]`, "must be a sender's name"},
		{`  repos = ["example-org/billing", "Example-Org/Billing"]`, "Repeated repositories"},
		{`  repos = ["billing"]`, "must be owner/name"},
		{`  developers = ["Someone@example.com"]`, "must be an email address in lowercase ASCII"},
		{`  developers = ["someoné@example.com"]`, "must be an email address in lowercase ASCII"},
		{`  developers = ["someone"]`, "must be an email address"},
		{`  developers = ["someone@example.com."]`, "must be an email address in lowercase ASCII"},
		{`  developers = ["someone@example..com"]`, "must be an email address in lowercase ASCII"},
		{`  developers = ["some!one@example.com"]`, "must be an email address in lowercase ASCII"},
	}
	steps := make([]resource.TestStep, 0, len(cases)+1)
	for _, c := range cases {
		steps = append(steps, resource.TestStep{Config: appConfig(env, name, c.body), PlanOnly: true, ExpectError: expectErr(c.want)})
	}
	steps = append(steps,
		resource.TestStep{Config: appConfig(env, "Billing", ""), PlanOnly: true, ExpectError: expectErr("lowercase letter or digit")},
		resource.TestStep{Config: appConfig(env, strings.Repeat("a", 65), ""), PlanOnly: true, ExpectError: expectErr("at most 64")},
	)
	runTest(t, resource.TestCase{Steps: steps})
}

// can_decide with a kind not known at plan time waits for the kind: the plan
// passes, and the apply checks it once it is known.
func TestApp_canDecideWithAKindNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name, sender := randName(), randName()
	config := func(kind string) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "kind" {
  input = %q
}

resource "autopilot_app" "test" {
  name    = %q
  accepts = [{ sender = %q, kinds = [terraform_data.kind.output], can_decide = true }]
}
`, kind, name, sender)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config("review-pr"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "accepts.0.can_decide", "true"),
					resource.TestCheckResourceAttr(appRes, "accepts.0.kinds.0", "review-pr"),
				),
			},
			{
				Config:      config("research"),
				ExpectError: expectErr("can_decide without review-pr"),
			},
		},
	})
}

// can_decide_own_pr with a can_decide not known at plan time waits for it:
// the plan passes, and the apply refuses it once can_decide is known to be
// false.
func TestApp_canDecideOwnPRWithCanDecideNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(decide bool) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "decide" {
  input = %t
}

resource "autopilot_app" "test" {
  name    = %q
  accepts = [{ sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = terraform_data.decide.output, can_decide_own_pr = true }]
}
`, decide, name)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "accepts.0.can_decide", "true"),
					resource.TestCheckResourceAttr(appRes, "accepts.0.can_decide_own_pr", "true"),
				),
			},
			{
				Config:      config(false),
				ExpectError: expectErr("can_decide_own_pr without can_decide"),
			},
		},
	})
}

// can_auto_merge with a kind not known at plan time waits for the kind too.
func TestApp_canAutoMergeWithAKindNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name, sender := randName(), randName()
	config := func(kind string) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "kind" {
  input = %q
}

resource "autopilot_app" "test" {
  name    = %q
  accepts = [{ sender = %q, kinds = [terraform_data.kind.output], can_auto_merge = true }]
}
`, kind, name, sender)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config("fix-error"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "accepts.0.can_auto_merge", "true"),
					resource.TestCheckResourceAttr(appRes, "accepts.0.kinds.0", "fix-error"),
				),
			},
			{
				Config:      config("research"),
				ExpectError: expectErr("can_auto_merge without a pull request kind"),
			},
		},
	})
}

// The accepts check skips an entry whose kinds aren't all known, and still
// refuses one whose known kinds leave out review-pr.
func TestAcceptsValidator_UnknownKind(t *testing.T) {
	ctx := context.Background()
	entry := func(kinds ...attr.Value) attr.Value {
		return types.ObjectValueMust(acceptAttrTypes, map[string]attr.Value{
			"sender":            types.StringValue("tracker"),
			"kinds":             types.SetValueMust(types.StringType, kinds),
			"can_decide":        types.BoolValue(true),
			"can_auto_merge":    types.BoolValue(false),
			"can_decide_own_pr": types.BoolNull(),
			"approve_up_to":     types.StringNull(),
		})
	}
	cases := []struct {
		name    string
		entry   attr.Value
		refused bool
	}{
		{"an unknown kind", entry(types.StringUnknown()), false},
		{"an unknown kind beside another", entry(types.StringValue("research"), types.StringUnknown()), false},
		{"review-pr", entry(types.StringValue("review-pr")), false},
		{"no review-pr", entry(types.StringValue("research")), true},
	}
	for _, c := range cases {
		req := validator.SetRequest{
			Path:        path.Root("accepts"),
			ConfigValue: types.SetValueMust(acceptObjectType, []attr.Value{c.entry}),
		}
		var resp validator.SetResponse
		acceptsValidator{}.ValidateSet(ctx, req, &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.name, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// The same for can_auto_merge: an entry whose kinds aren't all known waits,
// and one whose known kinds include neither implement-work-item nor fix-error
// is refused.
func TestAcceptsValidator_AutoMergeUnknownKind(t *testing.T) {
	ctx := context.Background()
	entry := func(kinds ...attr.Value) attr.Value {
		return types.ObjectValueMust(acceptAttrTypes, map[string]attr.Value{
			"sender":            types.StringValue("tracker"),
			"kinds":             types.SetValueMust(types.StringType, kinds),
			"can_decide":        types.BoolValue(false),
			"can_auto_merge":    types.BoolValue(true),
			"can_decide_own_pr": types.BoolNull(),
			"approve_up_to":     types.StringNull(),
		})
	}
	cases := []struct {
		name    string
		entry   attr.Value
		refused bool
	}{
		{"an unknown kind", entry(types.StringUnknown()), false},
		{"an unknown kind beside another", entry(types.StringValue("research"), types.StringUnknown()), false},
		{"implement-work-item", entry(types.StringValue("implement-work-item")), false},
		{"fix-error beside research", entry(types.StringValue("research"), types.StringValue("fix-error")), false},
		{"review-pr only", entry(types.StringValue("review-pr")), true},
		{"research only", entry(types.StringValue("research")), true},
	}
	for _, c := range cases {
		req := validator.SetRequest{
			Path:        path.Root("accepts"),
			ConfigValue: types.SetValueMust(acceptObjectType, []attr.Value{c.entry}),
		}
		var resp validator.SetResponse
		acceptsValidator{}.ValidateSet(ctx, req, &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.name, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// can_decide_own_pr is refused without can_decide (left out is false) and
// for a sender not built into AutoPilot, and waits while either is unknown.
func TestAcceptsValidator_OwnPR(t *testing.T) {
	ctx := context.Background()
	entry := func(sender types.String, canDecide, ownPR types.Bool) attr.Value {
		return types.ObjectValueMust(acceptAttrTypes, map[string]attr.Value{
			"sender":            sender,
			"kinds":             types.SetValueMust(types.StringType, []attr.Value{types.StringValue("review-pr")}),
			"can_decide":        canDecide,
			"can_auto_merge":    types.BoolNull(),
			"can_decide_own_pr": ownPR,
			"approve_up_to":     types.StringNull(),
		})
	}
	mcp, gh, tracker := types.StringValue("autopilot-mcp"), types.StringValue("autopilot-github"), types.StringValue("tracker")
	on, off := types.BoolValue(true), types.BoolValue(false)
	cases := []struct {
		name    string
		entry   attr.Value
		refused bool
	}{
		{"the MCP, with can_decide", entry(mcp, on, on), false},
		{"GitHub, with can_decide", entry(gh, on, on), false},
		{"can_decide left out", entry(mcp, types.BoolNull(), on), true},
		{"can_decide false", entry(gh, off, on), true},
		{"can_decide not known yet", entry(mcp, types.BoolUnknown(), on), false},
		{"a sender in the ledger", entry(tracker, on, on), true},
		{"a sender not known yet", entry(types.StringUnknown(), on, on), false},
		{"off, for a sender in the ledger", entry(tracker, off, off), false},
		{"left out", entry(tracker, off, types.BoolNull()), false},
		{"not known yet", entry(tracker, off, types.BoolUnknown()), false},
	}
	for _, c := range cases {
		req := validator.SetRequest{
			Path:        path.Root("accepts"),
			ConfigValue: types.SetValueMust(acceptObjectType, []attr.Value{c.entry}),
		}
		var resp validator.SetResponse
		acceptsValidator{}.ValidateSet(ctx, req, &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.name, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// A ceiling still unknown at apply is an error, never read as none, the
// widest setting.
func TestAcceptsFromSet_unknownCeiling(t *testing.T) {
	ctx := context.Background()
	entry := func(ceiling types.String) attr.Value {
		return types.ObjectValueMust(acceptAttrTypes, map[string]attr.Value{
			"sender":            types.StringValue("autopilot-github"),
			"kinds":             types.SetValueMust(types.StringType, []attr.Value{types.StringValue("review-pr")}),
			"can_decide":        types.BoolValue(true),
			"can_auto_merge":    types.BoolNull(),
			"can_decide_own_pr": types.BoolNull(),
			"approve_up_to":     ceiling,
		})
	}
	var diags diag.Diagnostics
	got := acceptsFromSet(ctx, types.SetValueMust(acceptObjectType, []attr.Value{entry(types.StringUnknown())}), &diags)
	if !diags.HasError() || got != nil {
		t.Errorf("unknown ceiling: accepts = %+v, diags = %v; want an error and nothing", got, diags)
	}
	diags = nil
	got = acceptsFromSet(ctx, types.SetValueMust(acceptObjectType, []attr.Value{entry(types.StringValue("low"))}), &diags)
	if diags.HasError() || len(got) != 1 || got[0].ApproveUpTo != "low" {
		t.Errorf("known ceiling: accepts = %+v, diags = %v", got, diags)
	}
}

// approve_up_to is refused without can_decide (left out is false), for any
// sender alike, and waits while can_decide is unknown.
func TestAcceptsValidator_ApproveUpTo(t *testing.T) {
	ctx := context.Background()
	entry := func(sender types.String, canDecide types.Bool, ceiling types.String) attr.Value {
		return types.ObjectValueMust(acceptAttrTypes, map[string]attr.Value{
			"sender":            sender,
			"kinds":             types.SetValueMust(types.StringType, []attr.Value{types.StringValue("review-pr")}),
			"can_decide":        canDecide,
			"can_auto_merge":    types.BoolNull(),
			"can_decide_own_pr": types.BoolNull(),
			"approve_up_to":     ceiling,
		})
	}
	gh, tracker := types.StringValue("autopilot-github"), types.StringValue("tracker")
	on, off := types.BoolValue(true), types.BoolValue(false)
	low := types.StringValue("low")
	cases := []struct {
		name    string
		entry   attr.Value
		refused bool
	}{
		{"GitHub, with can_decide", entry(gh, on, low), false},
		{"a sender in the ledger, with can_decide", entry(tracker, on, types.StringValue("high")), false},
		{"can_decide left out", entry(gh, types.BoolNull(), low), true},
		{"can_decide false", entry(tracker, off, low), true},
		{"can_decide not known yet", entry(gh, types.BoolUnknown(), low), false},
		{"left out", entry(tracker, off, types.StringNull()), false},
		{"not known yet", entry(tracker, off, types.StringUnknown()), false},
	}
	for _, c := range cases {
		req := validator.SetRequest{
			Path:        path.Root("accepts"),
			ConfigValue: types.SetValueMust(acceptObjectType, []attr.Value{c.entry}),
		}
		var resp validator.SetResponse
		acceptsValidator{}.ValidateSet(ctx, req, &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.name, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// A PATCH replaces a list as sent, so changing only the case of a repository
// is a change: planned, sent, and held.
func TestApp_caseOnlyChangeIsApplied(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, `  repos = ["Example-Org/Billing"]`)},
			{
				Config: appConfig(env, name, `  repos = ["example-org/billing"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemAttr(appRes, "repos.*", "example-org/billing"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); !slices.Equal(v.Repos, []string{"example-org/billing"}) {
							return fmt.Errorf("repos = %v", v.Repos)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, `  repos = ["example-org/billing"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// Removing accepts alone sends only accepts, as []: the app accepts no
// sender, and keeps the rest.
func TestApp_removingAcceptsAlone(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, fmt.Sprintf(`
  repos      = ["example-org/billing"]
  accepts    = [{ sender = %q, kinds = ["research"] }]
  developers = ["someone@example.com"]`, randName()))},
			{
				Config: appConfig(env, name, `
  repos      = ["example-org/billing"]
  developers = ["someone@example.com"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "accepts.#"),
					resource.TestCheckResourceAttr(appRes, "repos.#", "1"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 1 {
							return fmt.Errorf("%d changes, want 1", len(patches))
						}
						body := requestBody(t, patches[0])
						if got := keysOf(body); !slices.Equal(got, []string{"accepts"}) {
							return fmt.Errorf("the change sent %v, want only accepts", got)
						}
						if a, _ := body["accepts"].([]any); a == nil || len(a) != 0 {
							return fmt.Errorf("accepts sent as %v, want []", body["accepts"])
						}
						v, _ := env.fake.App(name)
						if len(v.Accepts) != 0 || len(v.Repos) != 1 || len(v.Developers) != 1 {
							return fmt.Errorf("AutoPilot holds %+v", v)
						}
						return nil
					},
				),
			},
		},
	})
}

// accepts = [] is an empty set in state (not null), with no change planned
// after.
func TestApp_acceptsEmptyList(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  accepts = []`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "accepts.#", "0"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
						if got := keysOf(requestBody(t, post)); !slices.Equal(got, []string{"accepts", "name"}) {
							return fmt.Errorf("the create sent %v", got)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, `  accepts = []`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// can_decide turned on outside Terraform shows as a change, and the apply
// turns it off again.
func TestApp_canDecideWidenedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, sender := randName(), randName()
	config := appConfig(env, name, fmt.Sprintf(`  accepts = [{ sender = %q, kinds = ["review-pr"] }]`, sender))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.Accepts[0].CanDecide = true })
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); len(v.Accepts) != 1 || v.Accepts[0].CanDecide {
						return fmt.Errorf("accepts = %+v, want can_decide off again", v.Accepts)
					}
					return nil
				},
			},
		},
	})
}

// can_auto_merge turned on outside Terraform shows as a change, and the apply
// turns it off again.
func TestApp_canAutoMergeWidenedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, sender := randName(), randName()
	config := appConfig(env, name, fmt.Sprintf(`  accepts = [{ sender = %q, kinds = ["implement-work-item"] }]`, sender))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.Accepts[0].CanAutoMerge = true })
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); len(v.Accepts) != 1 || v.Accepts[0].CanAutoMerge {
						return fmt.Errorf("accepts = %+v, want can_auto_merge off again", v.Accepts)
					}
					return nil
				},
			},
		},
	})
}

// can_decide_own_pr turned on outside Terraform shows as a change, and the
// apply turns it off again.
func TestApp_canDecideOwnPRWidenedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	config := appConfig(env, name, `  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"], can_decide = true }]`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.Accepts[0].CanDecideOwnPR = true })
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); len(v.Accepts) != 1 || v.Accepts[0].CanDecideOwnPR || !v.Accepts[0].CanDecide {
						return fmt.Errorf("accepts = %+v, want can_decide_own_pr off again", v.Accepts)
					}
					return nil
				},
			},
		},
	})
}

// An imported app's empty lists read as unset. A configuration that says []
// plans one update, which changes nothing at AutoPilot, and then nothing.
func TestApp_importThenEmptyLists(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name})
	config := appConfig(env, name, `
  repos         = []
  accepts       = []
  developers    = []
  github_logins = []`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "repos.#", "0"),
					resource.TestCheckResourceAttr(appRes, "accepts.#", "0"),
					resource.TestCheckResourceAttr(appRes, "developers.#", "0"),
					resource.TestCheckResourceAttr(appRes, "github_logins.#", "0"),
					// Sending [] for what is already empty changes nothing.
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
				),
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// Only AutoPilot's not_found refusal means an app is gone; a plain 404 fails
// the refresh or the delete.
func TestApp_onlyTheNotFoundRefusalMeansGone(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, "")},
			{
				PreConfig: func() {
					env.fake.RespondNext(http.MethodGet, path, http.StatusNotFound, "text/plain", "404 page not found")
				},
				Config:      appConfig(env, name, ""),
				ExpectError: expectErr("Error reading AutoPilot app ... this 404 is not one"),
			},
			{
				PreConfig: func() {
					env.fake.RespondNext(http.MethodDelete, path, http.StatusNotFound, "text/plain", "404 page not found")
				},
				Config:      appConfig(env, name, ""),
				Destroy:     true,
				ExpectError: expectErr("Error deleting AutoPilot app ... this 404 is not one"),
			},
			{
				PreConfig: func() {
					env.fake.OnNextRequest(http.MethodDelete, path, func() { env.fake.RemoveApp(name) })
				},
				Config:  appConfig(env, name, ""),
				Destroy: true,
			},
		},
	})
}

// lastAppPatch checks the body of the last change sent for an app, on the
// fake.
func lastAppPatch(t *testing.T, env *testEnv, name string, want map[string]any) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if env.live() {
			return nil
		}
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		if len(patches) == 0 {
			return fmt.Errorf("no change was sent")
		}
		if body := requestBody(t, patches[len(patches)-1]); !reflect.DeepEqual(body, want) {
			return fmt.Errorf("the change sent %v, want %v", body, want)
		}
		return nil
	}
}

// An app's credential policy is set, changed and taken away. Its two
// arguments are one policy, so a change to either sends both, and removing
// it sends credential null.
func TestApp_credentialPolicy(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `
  credential      = "seat_first"
  when_seats_full = "wait"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "credential", "seat_first"),
					resource.TestCheckResourceAttr(appRes, "when_seats_full", "wait"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
						body := requestBody(t, post)
						if body["credential"] != "seat_first" || body["when_seats_full"] != "wait" {
							return fmt.Errorf("the create sent %v", body)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, `
  credential      = "seat_first"
  when_seats_full = "wait"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, `
  credential      = "seat_first"
  when_seats_full = "fall_back"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "when_seats_full", "fall_back"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{"credential": "seat_first", "when_seats_full": "fall_back"}),
				),
			},
			{
				Config: appConfig(env, name, `  credential = "bedrock"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "credential", "bedrock"),
					resource.TestCheckNoResourceAttr(appRes, "when_seats_full"),
					lastAppPatch(t, env, name, map[string]any{"credential": "bedrock"}),
				),
			},
			{
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "credential"),
					resource.TestCheckNoResourceAttr(appRes, "when_seats_full"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "4"),
					lastAppPatch(t, env, name, map[string]any{"credential": nil}),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						if v, _ := env.fake.App(name); v.Credential != "" || v.WhenSeatsFull != "" {
							return fmt.Errorf("AutoPilot still holds %q, %q", v.Credential, v.WhenSeatsFull)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A change to another argument leaves the credential policy out, so the
// app keeps it.
func TestApp_credentialPolicyNotSentWhenUnchanged(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	policy := `
  credential      = "seat_first"
  when_seats_full = "fall_back"`
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, policy)},
			{
				Config: appConfig(env, name, policy+`
  developers = ["someone@example.com"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"developers": []any{"someone@example.com"}}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.Credential != "seat_first" || v.WhenSeatsFull != "fall_back" {
							return fmt.Errorf("AutoPilot holds %q, %q", v.Credential, v.WhenSeatsFull)
						}
						return nil
					},
				),
			},
		},
	})
}

// A credential policy changed outside Terraform shows as a change, and the
// apply puts the configured one back; one set outside Terraform on an app
// that configures none is taken away.
func TestApp_credentialPolicyChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, other := randName(), randName()
	policy := `
  credential      = "seat_first"
  when_seats_full = "fall_back"`
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, policy)},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) {
						v.Credential, v.WhenSeatsFull = "bedrock", ""
					})
				},
				Config: appConfig(env, name, policy),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.Credential != "seat_first" || v.WhenSeatsFull != "fall_back" {
						return fmt.Errorf("AutoPilot holds %q, %q", v.Credential, v.WhenSeatsFull)
					}
					return nil
				},
			},
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, other, "")},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(other, func(v *autopilottest.AppView) {
						v.Credential, v.WhenSeatsFull = "seat_first", "wait"
					})
				},
				Config: appConfig(env, other, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, other, map[string]any{"credential": nil}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(other); v.Credential != "" || v.WhenSeatsFull != "" {
							return fmt.Errorf("AutoPilot still holds %q, %q", v.Credential, v.WhenSeatsFull)
						}
						return nil
					},
				),
			},
		},
	})
}

// An imported app's credential policy is read into state, so a
// configuration that sets the same plans nothing.
func TestApp_importWithCredentialPolicy(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, Credential: "seat_first", WhenSeatsFull: "fall_back"})
	config := appConfig(env, name, `
  credential      = "seat_first"
  when_seats_full = "fall_back"`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// The credential policy's rules fail the plan.
func TestApp_credentialPolicyPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	cases := []struct {
		body string
		want string
	}{
		{`  credential = "seat_first"`, "when_seats_full is required with seat_first"},
		{`  when_seats_full = "wait"`, "when_seats_full only with seat_first"},
		{`
  credential      = "bedrock"
  when_seats_full = "fall_back"`, "when_seats_full only with seat_first"},
		{`  credential = "seats"`, "value must be one of"},
		{`  credential = "Bedrock"`, "value must be one of"},
		{`
  credential      = "seat_first"
  when_seats_full = "later"`, "value must be one of"},
	}
	steps := make([]resource.TestStep, 0, len(cases))
	for _, c := range cases {
		steps = append(steps, resource.TestStep{Config: appConfig(env, name, c.body), PlanOnly: true, ExpectError: expectErr(c.want)})
	}
	runTest(t, resource.TestCase{Steps: steps})
}

// A credential policy that is somehow still unknown at apply is an error,
// never sent as none: that would take the app's own policy away.
func TestUnknownCredentialPolicyIsAnError(t *testing.T) {
	var diags diag.Diagnostics
	m := appModel{Credential: types.StringUnknown(), WhenSeatsFull: types.StringNull()}
	if got := policyFromModel(m, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown credential gave %v, %v", got, diags)
	}
	diags = nil
	m = appModel{Credential: types.StringValue("seat_first"), WhenSeatsFull: types.StringUnknown()}
	if got := policyFromModel(m, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown when_seats_full gave %v, %v", got, diags)
	}
	diags = nil
	m = appModel{Credential: types.StringNull(), WhenSeatsFull: types.StringNull()}
	if got := policyFromModel(m, &diags); got == nil || got.Credential != "" || diags.HasError() {
		t.Errorf("no policy gave %v, %v; it takes the app's own away", got, diags)
	}
}

// A list that is somehow still unknown at apply is an error, never sent as
// []: an empty accepts or repos sent by mistake would take away the app's
// consent or its repositories.
func TestUnknownListIsAnErrorNotEmpty(t *testing.T) {
	ctx := context.Background()
	var diags diag.Diagnostics
	if got := acceptsFromSet(ctx, types.SetUnknown(acceptObjectType), &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown accepts gave %v, %v", got, diags)
	}
	diags = nil
	if got := stringsFromSet(ctx, types.SetUnknown(types.StringType), "repos", &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown repos gave %v, %v", got, diags)
	}
	diags = nil
	if got := stringsFromSet(ctx, types.SetNull(types.StringType), "repos", &diags); got != nil || diags.HasError() {
		t.Errorf("null repos gave %v, %v; null is simply not sent", got, diags)
	}
}

// An app's worker image and size are set, changed and taken away. The size's
// two arguments are one size, so a change to either sends both, and removing
// them sends both as null.
func TestApp_worker(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	big := `
  worker_image  = "ruby"
  worker_cpu    = 4096
  worker_memory = 16384`
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, big),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "worker_image", "ruby"),
					resource.TestCheckResourceAttr(appRes, "worker_cpu", "4096"),
					resource.TestCheckResourceAttr(appRes, "worker_memory", "16384"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
						body := requestBody(t, post)
						if body["worker_image"] != "ruby" || body["worker_cpu"] != float64(4096) || body["worker_memory"] != float64(16384) {
							return fmt.Errorf("the create sent %v", body)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, big),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// The same CPU with less memory still sends both.
				Config: appConfig(env, name, `
  worker_image  = "ruby"
  worker_cpu    = 4096
  worker_memory = 8192`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "worker_memory", "8192"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{"worker_cpu": float64(4096), "worker_memory": float64(8192)}),
				),
			},
			{
				// The opt-in image with a browser, and the image alone is sent.
				Config: appConfig(env, name, `
  worker_image  = "ruby-browser"
  worker_cpu    = 4096
  worker_memory = 8192`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "worker_image", "ruby-browser"),
					resource.TestCheckResourceAttr(appRes, "worker_memory", "8192"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "3"),
					lastAppPatch(t, env, name, map[string]any{"worker_image": "ruby-browser"}),
				),
			},
			{
				Config: appConfig(env, name, `  worker_image = "go"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "worker_image", "go"),
					resource.TestCheckNoResourceAttr(appRes, "worker_cpu"),
					resource.TestCheckNoResourceAttr(appRes, "worker_memory"),
					lastAppPatch(t, env, name, map[string]any{"worker_image": "go", "worker_cpu": nil, "worker_memory": nil}),
				),
			},
			{
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "worker_image"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "5"),
					lastAppPatch(t, env, name, map[string]any{"worker_image": nil}),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						if v, _ := env.fake.App(name); v.WorkerImage != "" || v.WorkerCPU != 0 || v.WorkerMemory != 0 {
							return fmt.Errorf("AutoPilot still holds %q, %d, %d", v.WorkerImage, v.WorkerCPU, v.WorkerMemory)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A change to another argument leaves the worker out, so the app keeps it.
func TestApp_workerNotSentWhenUnchanged(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	worker := `
  worker_image  = "python"
  worker_cpu    = 1024
  worker_memory = 4096`
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, worker)},
			{
				Config: appConfig(env, name, worker+`
  developers = ["someone@example.com"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"developers": []any{"someone@example.com"}}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.WorkerImage != "python" || v.WorkerCPU != 1024 || v.WorkerMemory != 4096 {
							return fmt.Errorf("AutoPilot holds %q, %d, %d", v.WorkerImage, v.WorkerCPU, v.WorkerMemory)
						}
						return nil
					},
				),
			},
		},
	})
}

// A worker changed outside Terraform shows as a change, and the apply puts
// the configured one back; one set outside Terraform on an app that
// configures none is taken away.
func TestApp_workerChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, other := randName(), randName()
	worker := `
  worker_image  = "ruby"
  worker_cpu    = 2048
  worker_memory = 16384`
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, worker)},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) {
						v.WorkerImage, v.WorkerCPU, v.WorkerMemory = "node", 2048, 8192
					})
				},
				Config: appConfig(env, name, worker),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{
						"worker_image": "ruby", "worker_cpu": float64(2048), "worker_memory": float64(16384),
					}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.WorkerImage != "ruby" || v.WorkerCPU != 2048 || v.WorkerMemory != 16384 {
							return fmt.Errorf("AutoPilot holds %q, %d, %d", v.WorkerImage, v.WorkerCPU, v.WorkerMemory)
						}
						return nil
					},
				),
			},
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, other, "")},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(other, func(v *autopilottest.AppView) {
						v.WorkerImage, v.WorkerCPU, v.WorkerMemory = "go", 4096, 16384
					})
				},
				Config: appConfig(env, other, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, other, map[string]any{"worker_image": nil, "worker_cpu": nil, "worker_memory": nil}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(other); v.WorkerImage != "" || v.WorkerCPU != 0 || v.WorkerMemory != 0 {
							return fmt.Errorf("AutoPilot still holds %q, %d, %d", v.WorkerImage, v.WorkerCPU, v.WorkerMemory)
						}
						return nil
					},
				),
			},
		},
	})
}

// An imported app's worker is read into state, so a configuration that sets
// the same plans nothing.
func TestApp_importWithWorker(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, WorkerImage: "ruby", WorkerCPU: 4096, WorkerMemory: 12288})
	config := appConfig(env, name, `
  worker_image  = "ruby"
  worker_cpu    = 4096
  worker_memory = 12288`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// The worker's rules fail the plan.
func TestApp_workerPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	cases := []struct {
		body string
		want string
	}{
		{`  worker_image = "rust"`, "value must be one of"},
		{`  worker_image = "Node"`, "value must be one of"},
		{`  worker_image = "ruby_browser"`, "value must be one of"},
		{`  worker_cpu = 4096`, "worker_memory is required with worker_cpu"},
		{`  worker_memory = 16384`, "worker_cpu is required with worker_memory"},
		{`
  worker_cpu    = 8192
  worker_memory = 16384`, "value must be one of"},
		{`
  worker_cpu    = 3072
  worker_memory = 8192`, "value must be one of"},
		{`
  worker_cpu    = 4096
  worker_memory = 30720`, "value must be between 512 and 16384"},
		{`
  worker_cpu    = 4096
  worker_memory = 4096`, "worker_memory doesn't go with worker_cpu"},
		{`
  worker_cpu    = 2048
  worker_memory = 8000`, "worker_memory doesn't go with worker_cpu"},
		{`
  worker_cpu    = 256
  worker_memory = 4096`, "worker_memory doesn't go with worker_cpu"},
	}
	steps := make([]resource.TestStep, 0, len(cases))
	for _, c := range cases {
		steps = append(steps, resource.TestStep{Config: appConfig(env, name, c.body), PlanOnly: true, ExpectError: expectErr(c.want)})
	}
	runTest(t, resource.TestCase{Steps: steps})
}

// Every size the plan allows is one the fake, like AutoPilot, takes, and
// every one it refuses, the fake refuses too.
func TestWorkerSizes_MatchFargate(t *testing.T) {
	allowed := 0
	for _, cpu := range []int64{128, 256, 512, 1024, 2048, 3072, 4096, 8192} {
		for memory := int64(256); memory <= 32768; memory += 256 {
			var fargate bool
			switch cpu {
			case 256:
				fargate = memory == 512 || memory == 1024 || memory == 2048
			case 512:
				fargate = memory >= 1024 && memory <= 4096 && memory%1024 == 0
			case 1024:
				fargate = memory >= 2048 && memory <= 8192 && memory%1024 == 0
			case 2048:
				fargate = memory >= 4096 && memory <= 16384 && memory%1024 == 0
			case 4096:
				fargate = memory >= 8192 && memory <= 30720 && memory%1024 == 0
			case 8192:
				fargate = memory >= 16384 && memory <= 61440 && memory%4096 == 0
			}
			want := fargate && cpu <= 4096 && memory <= 16384
			if got := slices.Contains(workerSizes[cpu], memory); got != want {
				t.Errorf("%d/%d: allowed = %v, want %v", cpu, memory, got, want)
			}
			if want {
				allowed++
			}
		}
	}
	if allowed != 36 {
		t.Errorf("%d sizes allowed, want 36", allowed)
	}
}

// A worker that is somehow still unknown at apply is an error, never sent as
// none: that would take the app's image or size away.
func TestUnknownWorkerIsAnError(t *testing.T) {
	var diags diag.Diagnostics
	if got := imageFromModel(appModel{WorkerImage: types.StringUnknown()}, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown worker_image gave %v, %v", got, diags)
	}
	diags = nil
	m := appModel{WorkerCPU: types.Int64Unknown(), WorkerMemory: types.Int64Value(8192)}
	if got := sizeFromModel(m, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown worker_cpu gave %v, %v", got, diags)
	}
	diags = nil
	m = appModel{WorkerCPU: types.Int64Value(2048), WorkerMemory: types.Int64Unknown()}
	if got := sizeFromModel(m, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown worker_memory gave %v, %v", got, diags)
	}
	diags = nil
	m = appModel{WorkerImage: types.StringNull(), WorkerCPU: types.Int64Null(), WorkerMemory: types.Int64Null()}
	if got := imageFromModel(m, &diags); got == nil || *got != "" || diags.HasError() {
		t.Errorf("no image gave %v, %v; it takes the app back to node", got, diags)
	}
	if got := sizeFromModel(m, &diags); got == nil || *got != (client.WorkerSize{}) || diags.HasError() {
		t.Errorf("no size gave %v, %v; it takes the app's size away", got, diags)
	}
}

// randGitHubLogin is a GitHub login with a random suffix, so live runs never
// collide.
func randGitHubLogin() string {
	return "tfacc-" + acctest.RandStringFromCharSet(10, "abcdefghijklmnopqrstuvwxyz0123456789")
}

// gitHubLoginsHCL renders pairs (login, developer, login, developer, ...) as
// a github_logins argument.
func gitHubLoginsHCL(pairs ...string) string {
	entries := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		entries = append(entries, fmt.Sprintf("    { login = %q, developer = %q },", pairs[i], pairs[i+1]))
	}
	return "  github_logins = [\n" + strings.Join(entries, "\n") + "\n  ]"
}

// An app's GitHub logins are set, changed with its developers in one write,
// and taken away.
func TestApp_gitHubLogins(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	devA, devB := randLogin(), randLogin()
	loginA, loginB, loginC := randGitHubLogin(), randGitHubLogin(), randGitHubLogin()
	accepts := `  accepts = [{ sender = "autopilot-github", kinds = ["review-pr"] }]`
	first := accepts + "\n  developers = " + hcl(devA, devB) + "\n" + gitHubLoginsHCL(loginA, devA, loginB, devB)
	// devB leaves, with their login, and devA gains a second login.
	second := accepts + "\n  developers = " + hcl(devA) + "\n" + gitHubLoginsHCL(loginA, devA, loginC, devA)
	third := accepts + "\n  developers = " + hcl(devA)
	sortedPairs := func(pairs ...string) []any {
		type pair struct{ login, developer string }
		var ps []pair
		for i := 0; i+1 < len(pairs); i += 2 {
			ps = append(ps, pair{pairs[i], pairs[i+1]})
		}
		slices.SortFunc(ps, func(x, y pair) int { return strings.Compare(x.login, y.login) })
		out := []any{}
		for _, p := range ps {
			out = append(out, map[string]any{"login": p.login, "developer": p.developer})
		}
		return out
	}

	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, first),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "github_logins.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "github_logins.*", map[string]string{"login": loginA, "developer": devA}),
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "github_logins.*", map[string]string{"login": loginB, "developer": devB}),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
						if got := requestBody(t, post)["github_logins"]; !reflect.DeepEqual(got, sortedPairs(loginA, devA, loginB, devB)) {
							return fmt.Errorf("the create sent github_logins %v", got)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, first),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, second),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "github_logins.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs(appRes, "github_logins.*", map[string]string{"login": loginC, "developer": devA}),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{
						"developers":    []any{devA},
						"github_logins": sortedPairs(loginA, devA, loginC, devA),
					}),
				),
			},
			{
				Config: appConfig(env, name, second),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Removing github_logins empties it, and leaves the developers.
				Config: appConfig(env, name, third),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "github_logins.#"),
					resource.TestCheckResourceAttr(appRes, "developers.#", "1"),
					lastAppPatch(t, env, name, map[string]any{"github_logins": []any{}}),
				),
			},
			{
				Config: appConfig(env, name, third),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A change to another argument leaves github_logins out, so the app keeps
// them; and an app that never sets them never sends them.
func TestApp_gitHubLoginsNotSentWhenUnchanged(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	logins := `
  developers = ["alice@example.org"]
` + gitHubLoginsHCL("alice-gh", "alice@example.org")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, logins)},
			{
				Config: appConfig(env, name, logins+`
  worker_image = "go"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"worker_image": "go"}),
					func(*terraform.State) error {
						want := []autopilottest.GitHubLogin{{Login: "alice-gh", Developer: "alice@example.org"}}
						if v, _ := env.fake.App(name); !slices.Equal(v.GitHubLogins, want) {
							return fmt.Errorf("AutoPilot holds %v", v.GitHubLogins)
						}
						return nil
					},
				),
			},
		},
	})
}

// GitHub logins changed outside Terraform show as a change, and the apply
// puts the configured ones back; ones set outside Terraform on an app that
// configures none are taken away.
func TestApp_gitHubLoginsChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, other := randName(), randName()
	config := `
  developers = ["alice@example.org", "bob@example.org"]
` + gitHubLoginsHCL("alice-gh", "alice@example.org")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, config)},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) {
						// The login now starts reviews in someone else's name.
						v.GitHubLogins = []autopilottest.GitHubLogin{{Login: "alice-gh", Developer: "bob@example.org"}}
					})
				},
				Config: appConfig(env, name, config),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"github_logins": []any{
						map[string]any{"login": "alice-gh", "developer": "alice@example.org"},
					}}),
					func(*terraform.State) error {
						want := []autopilottest.GitHubLogin{{Login: "alice-gh", Developer: "alice@example.org"}}
						if v, _ := env.fake.App(name); !slices.Equal(v.GitHubLogins, want) {
							return fmt.Errorf("AutoPilot holds %v", v.GitHubLogins)
						}
						return nil
					},
				),
			},
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, other, `  developers = ["alice@example.org"]`)},
			{
				PreConfig: func() {
					env.fake.ChangeAppOutOfBand(other, func(v *autopilottest.AppView) {
						v.GitHubLogins = []autopilottest.GitHubLogin{{Login: "someone-else", Developer: "alice@example.org"}}
					})
				},
				Config: appConfig(env, other, `  developers = ["alice@example.org"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "github_logins.#"),
					lastAppPatch(t, env, other, map[string]any{"github_logins": []any{}}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(other); len(v.GitHubLogins) != 0 {
							return fmt.Errorf("AutoPilot still holds %v", v.GitHubLogins)
						}
						return nil
					},
				),
			},
		},
	})
}

// An imported app's GitHub logins are read into state, so a configuration
// that sets the same plans nothing.
func TestApp_importWithGitHubLogins(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name:       name,
		Developers: []string{"alice@example.org"},
		GitHubLogins: []autopilottest.GitHubLogin{
			{Login: "alice-gh", Developer: "alice@example.org"},
			{Login: "alice_work", Developer: "alice@example.org"},
		},
	})
	config := appConfig(env, name, `
  developers = ["alice@example.org"]
`+gitHubLoginsHCL("alice_work", "alice@example.org", "alice-gh", "alice@example.org"))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// An imported app's can_decide_own_pr is read into state, so a
// configuration that sets it plans nothing, and one that leaves it out plans
// turning it off.
func TestApp_importWithCanDecideOwnPR(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		Accepts: []autopilottest.Accept{
			{Sender: "autopilot-mcp", Kinds: []string{"review-pr"}, CanDecide: true, CanDecideOwnPR: true},
		},
	})
	entry := `  accepts = [{ sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = true%s }]`
	on := appConfig(env, name, fmt.Sprintf(entry, ", can_decide_own_pr = true"))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             on,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: on,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, fmt.Sprintf(entry, "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); len(v.Accepts) != 1 || v.Accepts[0].CanDecideOwnPR || !v.Accepts[0].CanDecide {
						return fmt.Errorf("accepts = %+v, want can_decide_own_pr off", v.Accepts)
					}
					return nil
				},
			},
		},
	})
}

// The rules for GitHub logins fail the plan.
func TestApp_gitHubLoginsPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	devs := `  developers = ["alice@example.org", "bob@example.org"]
`
	cases := []struct {
		body string
		want string
	}{
		{devs + gitHubLoginsHCL("Alice-GH", "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL("-alice", "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL("_alice", "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL("alice.gh", "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL("alice@example.org", "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL(strings.Repeat("a", 40), "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL("", "alice@example.org"), "must be a GitHub login in lowercase"},
		{devs + gitHubLoginsHCL("alice-gh", "Alice@example.org"), "must be an email address in lowercase ASCII"},
		{devs + gitHubLoginsHCL("alice-gh", "alice"), "must be an email address in lowercase ASCII"},
		{devs + gitHubLoginsHCL("alice-gh", "alice@example.org", "alice-gh", "bob@example.org"), "GitHub login listed twice"},
		{devs + gitHubLoginsHCL("carol-gh", "carol@example.org"), "GitHub login for someone not in developers"},
		{gitHubLoginsHCL("alice-gh", "alice@example.org"), "GitHub login for someone not in developers"},
		{`  developers = []
` + gitHubLoginsHCL("alice-gh", "alice@example.org"), "GitHub login for someone not in developers"},
	}
	steps := make([]resource.TestStep, 0, len(cases)+2)
	for _, c := range cases {
		steps = append(steps, resource.TestStep{Config: appConfig(env, name, c.body), PlanOnly: true, ExpectError: expectErr(c.want)})
	}
	many := make([]string, 0, 202)
	for i := range 101 {
		many = append(many, fmt.Sprintf("login-%d", i), "alice@example.org")
	}
	steps = append(steps, resource.TestStep{Config: appConfig(env, name, devs+gitHubLoginsHCL(many...)), PlanOnly: true,
		ExpectError: expectErr("must contain at most 100 elements")})
	// What AutoPilot takes, the plan takes: a 39-character login, one that
	// starts with a digit, _ inside one, a developer with two logins, and
	// reviews from GitHub and the MCP that may decide, on the asker's own pull
	// request too. The plan is for a new app, so it is not empty.
	steps = append(steps, resource.TestStep{
		Config: appConfig(env, name, devs+`  accepts = [
    { sender = "autopilot-github", kinds = ["review-pr"], can_decide = true },
    { sender = "autopilot-mcp", kinds = ["review-pr"], can_decide = true, can_decide_own_pr = true },
  ]
`+gitHubLoginsHCL(strings.Repeat("a", 39), "alice@example.org", "0alice_work", "alice@example.org", "bob", "bob@example.org")),
		PlanOnly:           true,
		ExpectNonEmptyPlan: true,
	})
	runTest(t, resource.TestCase{Steps: steps})
}

// A developer not known at plan time waits: the plan passes, and the apply
// checks the pair once the developer is known.
func TestApp_gitHubLoginsWithADeveloperNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name, login := randName(), randGitHubLogin()
	dev, other := randLogin(), randLogin()
	config := func(developer, paired string) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "dev" {
  input = %q
}

resource "autopilot_app" "test" {
  name          = %q
  developers    = [terraform_data.dev.output]
  github_logins = [{ login = %q, developer = %q }]
}
`, developer, name, login, paired)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(dev, dev),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "developers.0", dev),
					resource.TestCheckResourceAttr(appRes, "github_logins.0.developer", dev),
				),
			},
			{
				// The new developer is unknown until terraform_data is
				// replaced, so the plan passes and the apply refuses.
				Config:      config(other, dev),
				ExpectError: expectErr("GitHub login for someone not in developers"),
			},
		},
	})
}

// The GitHub login rule is AutoPilot's, character for character.
func TestGitHubLoginPattern(t *testing.T) {
	for login, want := range map[string]bool{
		"a":                     true,
		"0":                     true,
		"octocat":               true,
		"octo-cat":              true,
		"octo_cat":              true,
		"octocat-":              true,
		"0octocat":              true,
		strings.Repeat("a", 39): true,
		strings.Repeat("a", 40): false,
		"":                      false,
		"Octocat":               false,
		"OCTOCAT":               false,
		"-octocat":              false,
		"_octocat":              false,
		"octo.cat":              false,
		"octo cat":              false,
		"octocat[bot]":          false,
		"octocät":               false,
		"octocat\n":             false,
	} {
		if got := gitHubLoginPattern.MatchString(login); got != want {
			t.Errorf("%q: matches = %v, want %v", login, got, want)
		}
	}
}

// The developer rule is AutoPilot's, step for step: what it takes, the plan
// takes, and what it refuses, the plan refuses.
func TestValidEmail(t *testing.T) {
	for email, want := range map[string]bool{
		"someone@example.com":                    true,
		"some.one+ap@example.com":                true,
		"some_one%x-y@mail.example.co":           true,
		"0@a.b":                                  true,
		strings.Repeat("a", 64) + "@example.com": true,
		strings.Repeat("a", 65) + "@example.com": false,
		"a@" + strings.Repeat("b", 248) + ".com": true,
		"a@" + strings.Repeat("b", 249) + ".com": false,
		"":                                       false,
		"someone":                                false,
		"@example.com":                           false,
		"someone@":                               false,
		"someone@example":                        false,
		"someone@.example.com":                   false,
		"someone@example.com.":                   false,
		"someone@example..com":                   false,
		"someone@example.com@example.com":        false,
		"Someone@example.com":                    false,
		"someone@Example.com":                    false,
		"someoné@example.com":                    false,
		"some one@example.com":                   false,
		"some!one@example.com":                   false,
		"some,one@example.com":                   false,
		"{someone}@example.com":                  false,
		"some..one@example.com":                  true,
		".someone@example.com":                   true,
	} {
		if got := validEmail(email); got != want {
			t.Errorf("%q: valid = %v, want %v", email, got, want)
		}
	}
}

// GitHub logins AutoPilot answered with map to state as the other lists do:
// none stays null where the configuration left them out.
func TestGitHubLoginsToSet(t *testing.T) {
	null := types.SetNull(gitHubLoginObjectType)
	empty := types.SetValueMust(gitHubLoginObjectType, nil)
	if got := gitHubLoginsToSet(nil, null); !got.IsNull() {
		t.Errorf("none, left out: %v, want null", got)
	}
	if got := gitHubLoginsToSet([]client.GitHubLogin{}, null); !got.IsNull() {
		t.Errorf("[], left out: %v, want null", got)
	}
	if got := gitHubLoginsToSet(nil, empty); got.IsNull() || len(got.Elements()) != 0 {
		t.Errorf("none, configured []: %v, want []", got)
	}
	got := gitHubLoginsToSet([]client.GitHubLogin{{Login: "alice-gh", Developer: "alice@example.org"}}, null)
	if got.IsNull() || len(got.Elements()) != 1 {
		t.Errorf("one, left out: %v, want it in state", got)
	}
}

// GitHub logins that are somehow still unknown at apply are an error, never
// sent as []: that would take every login away.
func TestUnknownGitHubLoginsAreAnError(t *testing.T) {
	ctx := context.Background()
	var diags diag.Diagnostics
	if got := gitHubLoginsFromSet(ctx, types.SetUnknown(gitHubLoginObjectType), &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown github_logins gave %v, %v", got, diags)
	}
	diags = nil
	withUnknown := types.SetValueMust(gitHubLoginObjectType, []attr.Value{
		types.ObjectValueMust(gitHubLoginAttrTypes, map[string]attr.Value{
			"login": types.StringValue("alice-gh"), "developer": types.StringUnknown(),
		}),
	})
	if got := gitHubLoginsFromSet(ctx, withUnknown, &diags); got != nil || !diags.HasError() {
		t.Errorf("a developer unknown gave %v, %v", got, diags)
	}
	diags = nil
	if got := gitHubLoginsFromSet(ctx, types.SetNull(gitHubLoginObjectType), &diags); got != nil || diags.HasError() {
		t.Errorf("null github_logins gave %v, %v; null is simply not sent", got, diags)
	}
}

// Automatic reviews are none unless set; set with nothing in them, every
// field is AutoPilot's default; they change with the configuration, a field
// left out going back to its default; and removing them turns them off.
func TestApp_autoReviewLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(auto string) string { return appConfig(env, name, auto) }
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
			{
				Config: config(`  auto_review = {}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.events.#", "2"),
					resource.TestCheckTypeSetElemAttr(appRes, "auto_review.events.*", "opened"),
					resource.TestCheckTypeSetElemAttr(appRes, "auto_review.events.*", "ready_for_review"),
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_day", "50"),
					resource.TestCheckResourceAttr(appRes, "auto_review.can_decide", "false"),
					resource.TestCheckResourceAttr(appRes, "auto_review.can_decide_own_pr", "false"),
					resource.TestCheckNoResourceAttr(appRes, "auto_review.approve_up_to"),
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50,
						})
					},
				),
			},
			{
				Config: config(`  auto_review = {}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: config(`
  auto_review = {
    events            = ["synchronize", "opened"]
    max_per_day       = 10
    can_decide        = true
    can_decide_own_pr = true
    approve_up_to     = "low"
  }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_day", "10"),
					resource.TestCheckResourceAttr(appRes, "auto_review.approve_up_to", "low"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{"opened", "synchronize"}, MaxPerDay: 10,
							CanDecide: true, CanDecideOwnPR: true, ApproveUpTo: "low",
						})
					},
				),
			},
			{
				// One setting: what it leaves out is its default again.
				Config: config(`  auto_review = { events = ["opened"] }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{Events: []string{"opened"}, MaxPerDay: 50})
				},
			},
			{
				// Taken out of the configuration, they are turned off.
				Config: config(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// checkAutoReview reads the app from AutoPilot, the fake or a live one, and
// checks its automatic reviews there (nil for none). own_prs left out of want
// is wait, bots left out none, the daily cap left out on and max_per_pr left
// out the default.
func (env *testEnv) checkAutoReview(t *testing.T, name string, want *client.AutoReview) error {
	app, err := env.apiClient(t).GetApp(context.Background(), name)
	if err != nil {
		return err
	}
	got := app.AutoReview
	switch {
	case want == nil && got == nil:
		return nil
	case want == nil || got == nil:
		return fmt.Errorf("auto_review = %+v at AutoPilot, want %+v", got, want)
	}
	if !slices.Equal(got.Events, want.Events) || !slices.Equal(got.Workflows, want.Workflows) ||
		got.MaxPerDay != want.MaxPerDay || got.CanDecide != want.CanDecide ||
		got.CanDecideOwnPR != want.CanDecideOwnPR || got.ApproveUpTo != want.ApproveUpTo || got.Gate != want.Gate ||
		got.OwnPRsOrWait() != want.OwnPRsOrWait() || !slices.Equal(got.Bots, want.Bots) ||
		got.DailyCapOn() != want.DailyCapOn() || got.MaxPerPROrDefault() != want.MaxPerPROrDefault() {
		return fmt.Errorf("auto_review = %+v at AutoPilot, want %+v", *got, *want)
	}
	return nil
}

// Automatic reviews are sent whole, and only when set or changed: an app
// without them sends nothing for them, so an AutoPilot that predates the
// field still takes it; a change to one field sends every one; removing
// them sends null.
func TestApp_autoReviewSentWhole(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  developers = ["someone@example.com"]`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					if _, sent := requestBody(t, post)["auto_review"]; sent {
						return fmt.Errorf("auto_review was sent for an app that leaves it out")
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `
  developers  = ["someone@example.com"]
  auto_review = { can_decide = true }`),
				Check: func(*terraform.State) error {
					patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
					body := requestBody(t, patches[len(patches)-1])
					if got, want := mustJSON(t, body), `{"auto_review":{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,"events":["opened","ready_for_review"],"max_per_day":50}}`; got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `
  developers  = ["someone@example.com"]
  auto_review = { can_decide = true, max_per_day = 5 }`),
				Check: func(*terraform.State) error {
					patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
					body := requestBody(t, patches[len(patches)-1])
					if got, want := mustJSON(t, body), `{"auto_review":{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,"events":["opened","ready_for_review"],"max_per_day":5}}`; got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `  developers = ["someone@example.com"]`),
				Check: func(*terraform.State) error {
					patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
					body := requestBody(t, patches[len(patches)-1])
					if got, want := mustJSON(t, body), `{"auto_review":null}`; got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
		},
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The plan refuses what AutoPilot refuses, before anything is sent.
func TestApp_autoReviewRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct{ auto, err string }{
		{`{ events = [] }`, "No event and no workflow"},
		{`{ events = ["pushed"] }`, "value must be one of"},
		{`{ events = ["Opened"] }`, "value must be one of"},
		{`{ events = ["reopened"] }`, "value must be one of"},
		{`{ max_per_day = 0 }`, "value must be between 1 and 200"},
		{`{ max_per_day = 201 }`, "value must be between 1 and 200"},
		{`{ can_decide_own_pr = true }`, "can_decide_own_pr without can_decide"},
		{`{ can_decide = false, can_decide_own_pr = true }`, "can_decide_own_pr without can_decide"},
		{`{ approve_up_to = "low" }`, "approve_up_to without can_decide"},
		{`{ can_decide = true, approve_up_to = "none" }`, "value must be one of"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{
					Config:      appConfig(env, randName(), "  auto_review = "+c.auto),
					ExpectError: expectErr(c.err),
				},
			},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// Automatic reviews changed or turned on outside Terraform show as a change,
// and the apply puts them back as the configuration says.
func TestApp_autoReviewChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		config  string
		outside func(v *autopilottest.AppView)
		check   func(a *autopilottest.AutoReview) bool
	}{
		{
			`  auto_review = { max_per_day = 5 }`,
			func(v *autopilottest.AppView) { v.AutoReview.MaxPerDay, v.AutoReview.CanDecide = 200, true },
			func(a *autopilottest.AutoReview) bool { return a != nil && a.MaxPerDay == 5 && !a.CanDecide },
		},
		{
			`  auto_review = { max_per_day = 5 }`,
			func(v *autopilottest.AppView) { v.AutoReview = nil },
			func(a *autopilottest.AutoReview) bool { return a != nil && a.MaxPerDay == 5 },
		},
		{
			``,
			func(v *autopilottest.AppView) {
				v.AutoReview = &autopilottest.AutoReview{Events: []string{"opened"}, MaxPerDay: 50, CanDecide: true}
			},
			func(a *autopilottest.AutoReview) bool { return a == nil },
		},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() { env.fake.ChangeAppOutOfBand(name, c.outside) },
					Config:    config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); !c.check(v.AutoReview) {
							return fmt.Errorf("auto_review = %+v, not put back", v.AutoReview)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's automatic reviews are read into state, so a
// configuration that says the same plans nothing, and one that leaves them
// out plans turning them off.
func TestApp_importWithAutoReview(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		AutoReview: &autopilottest.AutoReview{
			Events: []string{"opened", "synchronize"}, MaxPerDay: 20, CanDecide: true, ApproveUpTo: "medium",
		},
	})
	same := appConfig(env, name, `
  auto_review = {
    events        = ["opened", "synchronize"]
    max_per_day   = 20
    can_decide    = true
    approve_up_to = "medium"
  }`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview != nil {
						return fmt.Errorf("auto_review = %+v, want none", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// can_decide not known until apply: the plan waits, and the apply checks
// the knobs that need it then, before anything is sent.
func TestApp_autoReviewWithCanDecideNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(decide bool) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "decide" {
  input = %t
}

resource "autopilot_app" "test" {
  name        = %q
  auto_review = { can_decide = terraform_data.decide.output, approve_up_to = "low" }
}
`, decide, name)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.can_decide", "true"),
					resource.TestCheckResourceAttr(appRes, "auto_review.approve_up_to", "low"),
				),
			},
			{
				Config:      config(false),
				ExpectError: expectErr("approve_up_to without can_decide"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// A create, a change and a removal of automatic reviews whose answers are
// lost are each sent again and taken as the provider's own, and the state
// ends as the configuration says.
func TestApp_autoReviewLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, `  auto_review = { can_decide = true, approve_up_to = "medium" }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.approve_up_to", "medium"),
					func(*terraform.State) error {
						if n := len(env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")); n != 2 {
							return fmt.Errorf("%d creates, want the lost one sent again", n)
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, `  auto_review = { events = ["synchronize"] }`),
				Check: func(*terraform.State) error {
					v, _ := env.fake.App(name)
					if v.AutoReview == nil || v.AutoReview.CanDecide || v.AutoReview.ApproveUpTo != "" {
						return fmt.Errorf("auto_review = %+v, want it narrowed", v.AutoReview)
					}
					return nil
				},
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, ``),
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview != nil {
						return fmt.Errorf("auto_review = %+v, want none", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// A whole auto_review not known until apply gets its defaults then, with no
// inconsistent plan, and plans nothing after.
func TestApp_autoReviewWholeObjectNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	config := func(n int) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "auto" {
  input = { max_per_day = %d }
}

resource "autopilot_app" "test" {
  name        = %q
  auto_review = terraform_data.auto.output
}
`, n, name)
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: config(5),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_day", "5"),
					resource.TestCheckResourceAttr(appRes, "auto_review.events.#", "2"),
					resource.TestCheckResourceAttr(appRes, "auto_review.can_decide", "false"),
				),
			},
			{
				Config: config(6),
				Check:  resource.TestCheckResourceAttr(appRes, "auto_review.max_per_day", "6"),
			},
			{
				Config: config(6),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// AutoPilot's defaults written out, the events in another order or
// repeated, plan nothing against what AutoPilot keeps.
func TestApp_autoReviewDefaultsWrittenOutPlanNothing(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, `  auto_review = { events = ["ready_for_review", "opened", "opened"], max_per_day = 50, can_decide = false, can_decide_own_pr = false, approve_up_to = null }`)},
			{
				Config: appConfig(env, name, `  auto_review = {}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { events = ["synchronize", "ready_for_review", "opened"] }`),
			},
			{
				Config: appConfig(env, name, `  auto_review = { events = ["opened", "synchronize", "ready_for_review"] }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
	if n := len(env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)); n != 1 {
		t.Errorf("%d changes were sent, want 1", n)
	}
}

// workflowFile is a workflow file the tests list, on a branch by ref.
const workflowFile = "example-org/billing-api/.github/workflows/autopilot-review.yml"

// parseWorkflowRef takes what AutoPilot takes in auto_review.workflows and
// refuses the rest, saying why, step for step with AutoPilot's own rule.
func TestParseWorkflowRef(t *testing.T) {
	good := []string{
		workflowFile + "@refs/heads/main",
		"Example-Org/.github/.github/workflows/review.yaml@refs/heads/release/v2",
		"a/b/.github/workflows/c.yml@refs/heads/d",
		"a/a./.github/workflows/c.yml@refs/heads/feature/x_y-z.1",
		"a/.a/.github/workflows/a.yml.yml@refs/heads/a.b",
		"a/_/.github/workflows/..yml@refs/heads/lock",
		"a/b/.github/workflows/c.yml@refs/heads/a.lock.b",
		strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100) + "/.github/workflows/" + strings.Repeat("f", 200) +
			".yml@refs/heads/" + strings.Repeat("b", 200),
	}
	for _, s := range good {
		if _, problem := parseWorkflowRef(s); problem != "" {
			t.Errorf("%q refused: %s", s, problem)
		}
	}
	bad := []struct{ ref, problem string }{
		{workflowFile + "@refs/pull/5/merge", "pull request's ref"},
		{workflowFile + "@refs/tags/v1", "tag's ref"},
		{workflowFile + "@4f3e2d1c0b9a8f7e6d5c4b3a2f1e0d9c8b7a6f5e", "isn't owner/repo"},
		{workflowFile, "isn't owner/repo"},
		{workflowFile + "@main", "isn't owner/repo"},
		{workflowFile + "@refs/heads/", "isn't owner/repo"},
		{workflowFile + "@refs/heads/main\n", "isn't owner/repo"},
		{" " + workflowFile + "@refs/heads/main", "isn't owner/repo"},
		{"example-org/billing-api/.github/workflows/sub/r.yml@refs/heads/main", "isn't owner/repo"},
		{"example-org/billing-api/.github/actions/r.yml@refs/heads/main", "isn't owner/repo"},
		{"example-org/billing-api/.github/workflows/r.json@refs/heads/main", "isn't owner/repo"},
		{"example-org/billing-api/.github/workflows/.yml@refs/heads/main", "isn't owner/repo"},
		{"example-org/billing-api/.github/workflows/r.YML@refs/heads/main", "isn't owner/repo"},
		{"example_org/billing-api/.github/workflows/r.yml@refs/heads/main", "isn't owner/repo"},
		{strings.Repeat("o", 40) + "/r/.github/workflows/r.yml@refs/heads/main", "isn't owner/repo"},
		{"o/" + strings.Repeat("r", 101) + "/.github/workflows/r.yml@refs/heads/main", "isn't owner/repo"},
		{"o/r/.github/workflows/" + strings.Repeat("f", 201) + ".yml@refs/heads/main", "isn't owner/repo"},
		{"o/r/.github/workflows/r.yml@refs/heads/" + strings.Repeat("b", 201), "isn't owner/repo"},
		{"example-org/./.github/workflows/r.yml@refs/heads/main", "dots alone"},
		{"example-org/../.github/workflows/r.yml@refs/heads/main", "dots alone"},
		{"example-org/.../.github/workflows/r.yml@refs/heads/main", "dots alone"},
		{workflowFile + "@refs/heads/.hidden", "starts with"},
		{workflowFile + "@refs/heads/-x", "starts with"},
		{workflowFile + "@refs/heads//x", "starts with"},
		{workflowFile + "@refs/heads/../main", "starts with"},
		{workflowFile + "@refs/heads/main/", "ends with"},
		{workflowFile + "@refs/heads/x.", "ends with"},
		{workflowFile + "@refs/heads/x.lock", "ends with"},
		{workflowFile + "@refs/heads/a/b.lock", "ends with"},
		{workflowFile + "@refs/heads/a..b", "with .., // or /."},
		{workflowFile + "@refs/heads/a//b", "with .., // or /."},
		{workflowFile + "@refs/heads/a/.b", "with .., // or /."},
		{workflowFile + "@refs/heads/a b", "isn't owner/repo"},
		{workflowFile + "@refs/heads/a@b", "isn't owner/repo"},
		{workflowFile + "@refs/heads/a~b", "isn't owner/repo"},
	}
	for _, c := range bad {
		if _, problem := parseWorkflowRef(c.ref); !strings.Contains(problem, c.problem) {
			t.Errorf("%q: problem = %q, want one with %q", c.ref, problem, c.problem)
		}
	}
	// The key compares the repository without regard to case, and the file
	// and the branch exactly.
	key := func(s string) string {
		w, problem := parseWorkflowRef(s)
		if problem != "" {
			t.Fatalf("%q refused: %s", s, problem)
		}
		return w.key()
	}
	if key("Example-Org/Billing-API/.github/workflows/r.yml@refs/heads/main") != key("example-org/billing-api/.github/workflows/r.yml@refs/heads/main") {
		t.Error("the repository's case changes the key")
	}
	if key("o/r/.github/workflows/R.yml@refs/heads/main") == key("o/r/.github/workflows/r.yml@refs/heads/main") {
		t.Error("the file's case doesn't change the key")
	}
	if key("o/r/.github/workflows/r.yml@refs/heads/Main") == key("o/r/.github/workflows/r.yml@refs/heads/main") {
		t.Error("the branch's case doesn't change the key")
	}
}

// workflowRefValidator refuses a workflow AutoPilot would refuse, and waits
// for one not known yet.
func TestWorkflowRefValidator(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		value   types.String
		refused bool
	}{
		{types.StringValue(workflowFile + "@refs/heads/main"), false},
		{types.StringNull(), false},
		{types.StringUnknown(), false},
		{types.StringValue(workflowFile + "@refs/pull/1/merge"), true},
		{types.StringValue(workflowFile + "@refs/heads/x.lock"), true},
		{types.StringValue("example-org/../.github/workflows/r.yml@refs/heads/main"), true},
	}
	for _, c := range cases {
		req := validator.StringRequest{Path: path.Root("auto_review").AtName("workflows"), ConfigValue: c.value}
		var resp validator.StringResponse
		workflowRefValidator{}.ValidateString(ctx, req, &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.value, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// autoReviewConfig is an auto_review as the configuration holds it, every
// field but events and workflows left out.
func autoReviewConfig(events, workflows types.Set) autoReviewModel {
	return autoReviewModel{
		Events: events, Workflows: workflows, MaxPerDay: types.Int64Null(), CanDecide: types.BoolNull(),
		CanDecideOwnPR: types.BoolNull(), ApproveUpTo: types.StringNull(), Gate: types.BoolNull(),
		OwnPRs: types.StringNull(), Bots: types.SetNull(types.StringType),
	}
}

// strs is a set of strings, each value known.
func strs(values ...string) types.Set { return setFromStrings(values) }

// Two workflows that differ only in the case of owner/repo are refused, as
// AutoPilot refuses them; in the file's or the branch's case, they are two
// workflows. A value not known yet, or one its own validator refuses, is
// left alone.
func TestValidateAutoReviewWorkflows_CaseOnlyRepeats(t *testing.T) {
	main := workflowFile + "@refs/heads/main"
	cases := []struct {
		name      string
		workflows types.Set
		refused   bool
	}{
		{"one", strs(main), false},
		{"owner in another case", strs(main, "Example-Org/billing-api/.github/workflows/autopilot-review.yml@refs/heads/main"), true},
		{"repo in another case", strs(main, "example-org/Billing-API/.github/workflows/autopilot-review.yml@refs/heads/main"), true},
		{"file in another case", strs(main, "example-org/billing-api/.github/workflows/Autopilot-Review.yml@refs/heads/main"), false},
		{"branch in another case", strs(main, workflowFile+"@refs/heads/Main"), false},
		{"another branch", strs(main, workflowFile+"@refs/heads/release"), false},
		{".yaml beside .yml", strs(main, "example-org/billing-api/.github/workflows/autopilot-review.yaml@refs/heads/main"), false},
		{"an unknown value", types.SetValueMust(types.StringType, []attr.Value{types.StringValue(main), types.StringUnknown()}), false},
		{"refused on its own", strs("Example-Org/billing-api/.github/workflows/autopilot-review.yml@refs/pull/1/merge", main), false},
		{"null", types.SetNull(types.StringType), false},
		{"unknown", types.SetUnknown(types.StringType), false},
	}
	for _, c := range cases {
		var resp fwresource.ValidateConfigResponse
		validateAutoReviewWorkflows(autoReviewConfig(strs("opened"), c.workflows), &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.name, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// events may be empty only beside a workflow, and must be set, not left to
// its default, beside one. Workflows not known yet wait; one value not known
// yet is still one workflow.
func TestValidateAutoReviewEvents(t *testing.T) {
	main := workflowFile + "@refs/heads/main"
	oneUnknown := types.SetValueMust(types.StringType, []attr.Value{types.StringUnknown()})
	cases := []struct {
		name              string
		events, workflows types.Set
		refused           string
	}{
		{"defaults", types.SetNull(types.StringType), types.SetNull(types.StringType), ""},
		{"events alone", strs("opened"), types.SetNull(types.StringType), ""},
		{"no event alone", strs(), types.SetNull(types.StringType), "No event and no workflow"},
		{"no event and no workflow", strs(), strs(), "No event and no workflow"},
		{"no event, workflows not known yet", strs(), types.SetUnknown(types.StringType), ""},
		{"no event, a workflow not known yet", strs(), oneUnknown, ""},
		{"no event, a workflow", strs(), strs(main), ""},
		{"events and a workflow", strs("opened"), strs(main), ""},
		{"events not known yet, a workflow", types.SetUnknown(types.StringType), strs(main), ""},
		{"events left out, a workflow", types.SetNull(types.StringType), strs(main), "events is required with workflows"},
		{"events left out, a workflow not known yet", types.SetNull(types.StringType), oneUnknown, "events is required with workflows"},
		{"events left out, workflows not known yet", types.SetNull(types.StringType), types.SetUnknown(types.StringType), ""},
		{"events left out, no workflow", types.SetNull(types.StringType), strs(), ""},
	}
	for _, c := range cases {
		var resp fwresource.ValidateConfigResponse
		validateAutoReviewEvents(autoReviewConfig(c.events, c.workflows), &resp)
		got := ""
		if resp.Diagnostics.HasError() {
			got = resp.Diagnostics.Errors()[0].Summary()
		}
		if got != c.refused {
			t.Errorf("%s: refused with %q, want %q", c.name, got, c.refused)
		}
	}
}

// Workflows are none unless set; with them, events may be none; read back,
// they plan nothing in any order; set to null or [] they are none again,
// and removing auto_review turns it off.
func TestApp_autoReviewWorkflowsLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	main := workflowFile + "@refs/heads/main"
	shared := "Example-Org/.github/.github/workflows/autopilot-review.yaml@refs/heads/release/v2"
	config := func(auto string) string { return appConfig(env, name, auto) }
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(`  auto_review = { events = ["opened"] }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.workflows.#", "0"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: []string{"opened"}, MaxPerDay: 50})
					},
				),
			},
			{
				// Only the workflows ask.
				Config: config(fmt.Sprintf(`  auto_review = { events = [], workflows = %s }`, hcl(main, shared))),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.events.#", "0"),
					resource.TestCheckResourceAttr(appRes, "auto_review.workflows.#", "2"),
					resource.TestCheckTypeSetElemAttr(appRes, "auto_review.workflows.*", main),
					resource.TestCheckTypeSetElemAttr(appRes, "auto_review.workflows.*", shared),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{}, Workflows: []string{shared, main}, MaxPerDay: 50,
						})
					},
				),
			},
			{
				// In another order, or one listed twice, they plan nothing.
				Config: config(fmt.Sprintf(`  auto_review = { events = [], workflows = %s }`, hcl(shared, main, shared))),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: config(fmt.Sprintf(`
  auto_review = {
    events     = ["opened", "ready_for_review"]
    workflows  = %s
    can_decide = true
  }`, hcl(main))),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{
						Events: []string{"opened", "ready_for_review"}, Workflows: []string{main}, MaxPerDay: 50, CanDecide: true,
					})
				},
			},
			{
				// null is the default, none.
				Config: config(`  auto_review = { events = ["opened", "ready_for_review"], workflows = null, can_decide = true }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.workflows.#", "0"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, CanDecide: true,
						})
					},
				),
			},
			{
				// [] is the same as null, and as leaving it out.
				Config: config(`  auto_review = { workflows = [], can_decide = true }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: config(fmt.Sprintf(`  auto_review = { events = [], workflows = %s }`, hcl(main))),
			},
			{
				Config: config(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// Workflows are sent sorted and each once, and only when there are some: an
// auto_review with none sends no workflows field, so an AutoPilot that
// predates the field still takes it.
func TestApp_autoReviewWorkflowsSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	main := workflowFile + "@refs/heads/main"
	shared := "Example-Org/.github/.github/workflows/autopilot-review.yaml@refs/heads/release/v2"
	lastBody := func() string {
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		return mustJSON(t, requestBody(t, patches[len(patches)-1]))
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  auto_review = {}`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					auto, _ := requestBody(t, post)["auto_review"].(map[string]any)
					if _, sent := auto["workflows"]; sent || auto == nil {
						return fmt.Errorf("auto_review = %v, want it without workflows", auto)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, fmt.Sprintf(`  auto_review = { events = [], workflows = %s }`, hcl(main, shared))),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"can_decide":false,"can_decide_own_pr":false,"events":[],"max_per_day":50,"workflows":["` +
						shared + `","` + main + `"]}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { events = ["opened"], workflows = [] }`),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"can_decide":false,"can_decide_own_pr":false,"events":["opened"],"max_per_day":50}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
		},
	})
}

// The plan refuses what AutoPilot refuses in workflows and the events beside
// them, before anything is sent.
func TestApp_autoReviewWorkflowsRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	main := workflowFile + "@refs/heads/main"
	var many []string
	for i := range 21 {
		many = append(many, fmt.Sprintf("example-org/billing-api/.github/workflows/w%d.yml@refs/heads/main", i))
	}
	cases := []struct{ auto, err string }{
		{fmt.Sprintf(`{ workflows = %s }`, hcl(main)), "events is required with workflows"},
		{fmt.Sprintf(`{ workflows = %s, events = null }`, hcl(main)), "events is required with workflows"},
		{fmt.Sprintf(`{ workflows = %s, max_per_day = 5 }`, hcl(main)), "events is required with workflows"},
		{`{ events = [], workflows = [] }`, "No event and no workflow"},
		{`{ events = [], workflows = null }`, "No event and no workflow"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl(workflowFile+"@refs/pull/1/merge")), "Invalid workflow ... pull request's ref"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl(workflowFile+"@refs/tags/v1")), "Invalid workflow ... tag's ref"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl(workflowFile+"@refs/heads/x.lock")), "Invalid workflow"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl(workflowFile+"@refs/heads/a..b")), "Invalid workflow"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl("example-org/../.github/workflows/r.yml@refs/heads/main")), "Invalid workflow"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl("example-org/billing-api/.github/workflows/sub/r.yml@refs/heads/main")), "Invalid workflow"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`,
			hcl(main, "Example-Org/Billing-API/.github/workflows/autopilot-review.yml@refs/heads/main")), "Repeated workflow"},
		{fmt.Sprintf(`{ events = [], workflows = %s }`, hcl(many...)), "set must contain at most 20 elements"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{
					Config:      appConfig(env, randName(), "  auto_review = "+c.auto),
					ExpectError: expectErr(c.err),
				},
			},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// Workflows not known until apply: the plan waits, and the apply checks the
// events beside them then, before anything is sent.
func TestApp_autoReviewWorkflowsNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	main := workflowFile + "@refs/heads/main"
	config := func(workflows, events string) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "workflows" {
  input = %s
}

resource "autopilot_app" "test" {
  name        = %q
  auto_review = { workflows = terraform_data.workflows.output%s }
}
`, workflows, name, events)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(hcl(main), ", events = []"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.events.#", "0"),
					resource.TestCheckResourceAttr(appRes, "auto_review.workflows.#", "1"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: []string{}, Workflows: []string{main}, MaxPerDay: 50})
					},
				),
			},
			{
				// No workflow after all, and no event.
				Config:      config("[]", ", events = []"),
				ExpectError: expectErr("No event and no workflow"),
			},
			{
				// A workflow after all, and the events left out.
				Config:      config(hcl(workflowFile+"@refs/heads/release"), ""),
				ExpectError: expectErr("events is required with workflows"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// Workflows changed outside Terraform show as a change, and the apply puts
// them back as the configuration says.
func TestApp_autoReviewWorkflowsChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	main := workflowFile + "@refs/heads/main"
	other := workflowFile + "@refs/heads/other"
	cases := []struct {
		config  string
		outside func(v *autopilottest.AppView)
		want    []string
	}{
		{
			`  auto_review = { events = ["opened"] }`,
			func(v *autopilottest.AppView) { v.AutoReview.Workflows = []string{other} },
			nil,
		},
		{
			fmt.Sprintf(`  auto_review = { events = [], workflows = %s }`, hcl(main)),
			func(v *autopilottest.AppView) { v.AutoReview.Workflows = []string{main, other} },
			[]string{main},
		},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() { env.fake.ChangeAppOutOfBand(name, c.outside) },
					Config:    config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || !slices.Equal(v.AutoReview.Workflows, c.want) {
							return fmt.Errorf("auto_review = %+v, not put back", v.AutoReview)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's workflows are read into state, so a configuration that
// lists the same in another order plans nothing.
func TestApp_importWithAutoReviewWorkflows(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	main := workflowFile + "@refs/heads/main"
	shared := "Example-Org/.github/.github/workflows/autopilot-review.yaml@refs/heads/release/v2"
	env.fake.SeedApp(autopilottest.AppView{
		Name:       name,
		AutoReview: &autopilottest.AutoReview{Events: []string{}, Workflows: []string{main, shared}, MaxPerDay: 50},
	})
	same := appConfig(env, name, fmt.Sprintf(`  auto_review = { events = [], workflows = %s }`, hcl(shared, main)))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// everyEvent is auto_review's events with every event, as the gate needs
// without a workflow.
const everyEvent = `events = ["opened", "ready_for_review", "synchronize"]`

// The gate is off unless set: on, it reads back on and plans nothing; a
// change to another field keeps it on; false, or left out, turns it off and
// plans nothing after; beside a workflow it needs no event; and removing
// auto_review turns everything off.
func TestApp_autoReviewGateLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	main := workflowFile + "@refs/heads/main"
	every := []string{"opened", "ready_for_review", "synchronize"}
	config := func(auto string) string { return appConfig(env, name, auto) }
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(`  auto_review = { can_decide = true, ` + everyEvent + ` }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: every, MaxPerDay: 50, CanDecide: true})
					},
				),
			},
			{
				Config: config(`  auto_review = { can_decide = true, gate = true, ` + everyEvent + ` }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "true"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: every, MaxPerDay: 50, CanDecide: true, Gate: true})
					},
				),
			},
			{
				Config: config(`  auto_review = { can_decide = true, gate = true, ` + everyEvent + ` }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// A change to another field sends the gate too.
				Config: config(`  auto_review = { can_decide = true, gate = true, max_per_day = 10, ` + everyEvent + ` }`),
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{Events: every, MaxPerDay: 10, CanDecide: true, Gate: true})
				},
			},
			{
				Config: config(`  auto_review = { can_decide = true, gate = false, max_per_day = 10, ` + everyEvent + ` }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: every, MaxPerDay: 10, CanDecide: true})
					},
				),
			},
			{
				// Left out is false, its default.
				Config: config(`  auto_review = { can_decide = true, max_per_day = 10, ` + everyEvent + ` }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Beside a workflow, no event is needed.
				Config: config(fmt.Sprintf(`  auto_review = { can_decide = true, gate = true, events = [], workflows = %s }`, hcl(main))),
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{
						Events: []string{}, Workflows: []string{main}, MaxPerDay: 50, CanDecide: true, Gate: true,
					})
				},
			},
			{
				Config: config(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// The gate is sent only when on, as true: a create and a change that turn it
// on send it, a change to another field while it is on sends it again, and
// one that turns it off leaves it out, never sending false, so an AutoPilot
// that predates the field still takes an app without it.
func TestApp_autoReviewGateSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	lastBody := func() string {
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		return mustJSON(t, requestBody(t, patches[len(patches)-1]))
	}
	const all = `"events":["opened","ready_for_review","synchronize"]`
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  auto_review = { can_decide = true, gate = true, `+everyEvent+` }`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					want := `{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,` + all + `,"gate":true,"max_per_day":50}`
					if got := mustJSON(t, requestBody(t, post)["auto_review"]); got != want {
						return fmt.Errorf("auto_review = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { can_decide = true, gate = true, max_per_day = 5, `+everyEvent+` }`),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,` + all + `,"gate":true,"max_per_day":5}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { can_decide = true, gate = false, max_per_day = 5, `+everyEvent+` }`),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,` + all + `,"max_per_day":5}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				// With the gate off, a change to another field never sends it.
				Config: appConfig(env, name, `  auto_review = { can_decide = true, gate = false, max_per_day = 6, `+everyEvent+` }`),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,` + all + `,"max_per_day":6}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
		},
	})
}

// The plan refuses a gate AutoPilot refuses, before anything is sent:
// without can_decide, and without every event or a workflow (events left
// out are opened and ready_for_review).
func TestApp_autoReviewGateRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	main := workflowFile + "@refs/heads/main"
	cases := []struct{ auto, err string }{
		{`{ gate = true, ` + everyEvent + ` }`, "gate without can_decide"},
		{`{ gate = true, can_decide = false, ` + everyEvent + ` }`, "gate without can_decide"},
		{`{ gate = true }`, "gate without can_decide ... gate needs every event"},
		{`{ gate = true, can_decide = true }`, "gate needs every event"},
		{`{ gate = true, can_decide = true, events = ["opened", "synchronize"] }`, "gate needs every event"},
		{`{ gate = true, can_decide = true, events = ["synchronize"] }`, "gate needs every event"},
		{`{ gate = true, can_decide = true, events = [] }`, "gate needs every event"},
		{fmt.Sprintf(`{ gate = true, can_decide = true, workflows = %s }`, hcl(main)), "events is required with workflows"},
		{fmt.Sprintf(`{ gate = true, events = [], workflows = %s }`, hcl(main)), "gate without can_decide"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{
					Config:      appConfig(env, randName(), "  auto_review = "+c.auto),
					ExpectError: expectErr(c.err),
				},
			},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// The gate's rule waits for a value not known yet, which Terraform checks
// again at apply: can_decide, the events, one of the events, or the
// workflows. A workflow not known yet is still a workflow, and a gate off,
// left out or not known yet needs nothing.
func TestValidateAutoReviewGate(t *testing.T) {
	main := workflowFile + "@refs/heads/main"
	oneUnknown := types.SetValueMust(types.StringType, []attr.Value{types.StringUnknown()})
	someUnknown := types.SetValueMust(types.StringType, []attr.Value{types.StringValue("opened"), types.StringUnknown()})
	null := types.SetNull(types.StringType)
	every := strs("opened", "ready_for_review", "synchronize")
	cases := []struct {
		name              string
		gate, decide      types.Bool
		events, workflows types.Set
		refused           []string
	}{
		{"on, every event", types.BoolValue(true), types.BoolValue(true), every, null, nil},
		{"on, a workflow", types.BoolValue(true), types.BoolValue(true), strs(), strs(main), nil},
		{"on, a workflow and some events", types.BoolValue(true), types.BoolValue(true), strs("opened"), strs(main), nil},
		{"on, a workflow not known yet", types.BoolValue(true), types.BoolValue(true), strs(), oneUnknown, nil},
		{"on, workflows not known yet", types.BoolValue(true), types.BoolValue(true), strs(), types.SetUnknown(types.StringType), nil},
		{"on, events not known yet", types.BoolValue(true), types.BoolValue(true), types.SetUnknown(types.StringType), null, nil},
		{"on, an event not known yet", types.BoolValue(true), types.BoolValue(true), someUnknown, null, nil},
		{"on, can_decide not known yet", types.BoolValue(true), types.BoolUnknown(), every, null, nil},
		{"on, events left out", types.BoolValue(true), types.BoolValue(true), null, null, []string{"gate needs every event"}},
		{"on, events left out, no workflow", types.BoolValue(true), types.BoolValue(true), null, strs(), []string{"gate needs every event"}},
		{"on, two events", types.BoolValue(true), types.BoolValue(true), strs("opened", "synchronize"), null, []string{"gate needs every event"}},
		{"on, no event", types.BoolValue(true), types.BoolValue(true), strs(), null, []string{"gate needs every event"}},
		{"on, can_decide left out", types.BoolValue(true), types.BoolNull(), every, null, []string{"gate without can_decide"}},
		{"on, can_decide false", types.BoolValue(true), types.BoolValue(false), every, null, []string{"gate without can_decide"}},
		{"on, neither", types.BoolValue(true), types.BoolNull(), null, null, []string{"gate without can_decide", "gate needs every event"}},
		{"off", types.BoolValue(false), types.BoolNull(), null, null, nil},
		{"left out", types.BoolNull(), types.BoolNull(), null, null, nil},
		{"not known yet", types.BoolUnknown(), types.BoolNull(), null, null, nil},
	}
	for _, c := range cases {
		m := autoReviewConfig(c.events, c.workflows)
		m.Gate, m.CanDecide = c.gate, c.decide
		var resp fwresource.ValidateConfigResponse
		validateAutoReviewGate(m, &resp)
		var got []string
		for _, d := range resp.Diagnostics.Errors() {
			got = append(got, d.Summary())
		}
		if !slices.Equal(got, c.refused) {
			t.Errorf("%s: refused with %q, want %q", c.name, got, c.refused)
		}
	}
}

// can_decide not known until apply: the plan waits, and the apply checks the
// gate then, before anything is sent.
func TestApp_autoReviewGateWithCanDecideNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(decide bool) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "decide" {
  input = %t
}

resource "autopilot_app" "test" {
  name        = %q
  auto_review = { can_decide = terraform_data.decide.output, gate = true, %s }
}
`, decide, name, everyEvent)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.can_decide", "true"),
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "true"),
				),
			},
			{
				Config:      config(false),
				ExpectError: expectErr("gate without can_decide"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// The gate turned on or off outside Terraform shows as a change, and the
// apply puts it back as the configuration says.
func TestApp_autoReviewGateChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		config  string
		outside bool
	}{
		{`  auto_review = { can_decide = true, gate = true, ` + everyEvent + ` }`, false},
		{`  auto_review = { can_decide = true, ` + everyEvent + ` }`, true},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.AutoReview.Gate = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.Gate == c.outside {
							return fmt.Errorf("auto_review = %+v, not put back", v.AutoReview)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's gate is read into state, so a configuration that turns
// it on plans nothing, and one that leaves it out plans turning it off.
func TestApp_importWithAutoReviewGate(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		AutoReview: &autopilottest.AutoReview{
			Events: []string{"opened", "ready_for_review", "synchronize"}, MaxPerDay: 50, CanDecide: true, Gate: true,
		},
	})
	same := appConfig(env, name, `  auto_review = { can_decide = true, gate = true, `+everyEvent+` }`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { can_decide = true, `+everyEvent+` }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.Gate {
						return fmt.Errorf("auto_review = %+v, want the gate off", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// A create for a name AutoPilot already holds is told apart by the gate too,
// since AutoPilot compares it with the other fields: an app that has it on
// differs from a configuration that leaves it out, and is the same as one
// that turns it on (which is still not taken over, as no app is).
func TestApp_autoReviewGateDecidesWhetherARecordIsTheSame(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		AutoReview: &autopilottest.AutoReview{
			Events: []string{"opened", "ready_for_review", "synchronize"}, MaxPerDay: 50, CanDecide: true, Gate: true,
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, `  auto_review = { can_decide = true, `+everyEvent+` }`),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, `  auto_review = { can_decide = true, gate = true, `+everyEvent+` }`),
				ExpectError: expectErr("An app with this name already exists ... exactly these values"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 || v.AutoReview == nil || !v.AutoReview.Gate {
		t.Errorf("the existing app was changed: lock_version %d, auto_review %+v", v.LockVersion, v.AutoReview)
	}
}

// A create that turns the gate on, and a change that turns it off, whose
// answers are lost are sent again and taken as the provider's own.
func TestApp_autoReviewGateLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, `  auto_review = { can_decide = true, gate = true, `+everyEvent+` }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "true"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
						if len(posts) != 2 || posts[0].Status != http.StatusCreated || posts[1].Status != http.StatusOK {
							return fmt.Errorf("want a 201 whose answer was lost, then a 200 for the same create; got %d creates", len(posts))
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, `  auto_review = { can_decide = true, `+everyEvent+` }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK || patches[1].Header.Get("If-Match") != `"1"` {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.Gate {
							return fmt.Errorf("auto_review = %+v, want the gate off", v.AutoReview)
						}
						return nil
					},
				),
			},
		},
	})
}

// An AutoPilot that predates the gate takes auto_review that leaves it out
// or sets it to false, and plans nothing after, since its answer without the
// field reads as off. Rolled back past it, AutoPilot reads as the gate off:
// a configuration that still turns it on is refused, one that takes it out
// applies other changes and plans nothing, and once AutoPilot is rolled
// forward what it kept shows as a change and is taken away.
func TestApp_autoReviewGateWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "auto_review/gate")

	older.Store(true)
	for _, auto := range []string{
		`  auto_review = { can_decide = true, ` + everyEvent + ` }`,
		`  auto_review = { can_decide = true, gate = false, ` + everyEvent + ` }`,
	} {
		config := appConfig(env, randName(), auto)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{Config: config, PlanOnly: true},
			},
		})
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			// A create that turns it on is refused before anything is made.
			Config:      appConfig(env, randName(), `  auto_review = { can_decide = true, gate = true, `+everyEvent+` }`),
			ExpectError: expectErr("auto_review ... doesn't know this field"),
		}},
	})

	older.Store(false)
	name := randName()
	config := func(gate, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n  auto_review = { can_decide = true, %s%s }", hcl(dev), gate, everyEvent))
	}
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config("gate = true, ", alice)},
			{
				// Rolled back, a configuration that turns it on is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config("gate = true, ", alice),
				ExpectError: expectErr("auto_review ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as having it off, so nothing shows
				// as a change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is taken away.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.Gate {
							return fmt.Errorf("auto_review = %+v, want the gate off", v.AutoReview)
						}
						return nil
					},
				),
			},
			{Config: config("", bob), PlanOnly: true},
		},
	})
}

// gatedAutoReview is auto_review with the gate on, as own_prs needs, and the
// fields given before the events.
func gatedAutoReview(more string) string {
	return "  auto_review = { can_decide = true, gate = true, " + more + everyEvent + " }"
}

// own_prs is wait unless set: pass and review read back and plan nothing; a
// change to another field keeps it; wait, or left out, puts it back and
// plans nothing after; beside a workflow it works as beside every event; wait
// needs no gate; and removing auto_review turns everything off.
func TestApp_autoReviewOwnPRsLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	main := workflowFile + "@refs/heads/main"
	every := []string{"opened", "ready_for_review", "synchronize"}
	config := func(auto string) string { return appConfig(env, name, auto) }
	gated := func(maxPerDay int64, own string) *client.AutoReview {
		return &client.AutoReview{Events: every, MaxPerDay: maxPerDay, CanDecide: true, Gate: true, OwnPRs: own}
	}
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
	}
	empty := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(gatedAutoReview("")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, gated(50, "wait")) },
				),
			},
			{
				Config:           config(gatedAutoReview(`own_prs = "pass", `)),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "pass"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, gated(50, "pass")) },
				),
			},
			{
				Config:           config(gatedAutoReview(`own_prs = "pass", `)),
				ConfigPlanChecks: empty,
			},
			{
				Config:           config(gatedAutoReview(`own_prs = "review", `)),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, gated(50, "review")) },
				),
			},
			{
				// A change to another field sends own_prs too.
				Config: config(gatedAutoReview(`own_prs = "review", max_per_day = 10, `)),
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, gated(10, "review"))
				},
			},
			{
				Config:           config(gatedAutoReview(`own_prs = "wait", max_per_day = 10, `)),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, gated(10, "wait")) },
				),
			},
			{
				// Left out is wait, its default.
				Config:           config(gatedAutoReview(`max_per_day = 10, `)),
				ConfigPlanChecks: empty,
			},
			{
				// Beside a workflow, as beside every event.
				Config: config(fmt.Sprintf(`  auto_review = { can_decide = true, gate = true, own_prs = "pass", events = [], workflows = %s }`,
					hcl(main))),
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{
						Events: []string{}, Workflows: []string{main}, MaxPerDay: 50, CanDecide: true, Gate: true, OwnPRs: "pass",
					})
				},
			},
			{
				// wait needs no gate.
				Config: config(`  auto_review = { can_decide = true, own_prs = "wait" }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "false"),
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, CanDecide: true,
						})
					},
				),
			},
			{
				Config:           config(`  auto_review = { can_decide = true, own_prs = "wait" }`),
				ConfigPlanChecks: empty,
			},
			{
				Config:           config(""),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// own_prs is sent only as pass or review: a create and a change that set it
// send it, a change to another field while it is set sends it again, and one
// that puts it back to wait leaves it out, never sending wait, so an
// AutoPilot that predates the field still takes an app without it.
func TestApp_autoReviewOwnPRsSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	lastBody := func() string {
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		return mustJSON(t, requestBody(t, patches[len(patches)-1]))
	}
	const head = `{"auto_review":{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,` +
		`"events":["opened","ready_for_review","synchronize"],"gate":true,`
	sends := func(want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if got := lastBody(); got != want {
				return fmt.Errorf("body = %s, want %s", got, want)
			}
			return nil
		}
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, gatedAutoReview(`own_prs = "pass", `)),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					want := `{"approve_up_to":null,"can_decide":true,"can_decide_own_pr":false,` +
						`"events":["opened","ready_for_review","synchronize"],"gate":true,"max_per_day":50,"own_prs":"pass"}`
					if got := mustJSON(t, requestBody(t, post)["auto_review"]); got != want {
						return fmt.Errorf("auto_review = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, gatedAutoReview(`own_prs = "review", max_per_day = 5, `)),
				Check:  sends(head + `"max_per_day":5,"own_prs":"review"}}`),
			},
			{
				// A change to another field sends it again.
				Config: appConfig(env, name, gatedAutoReview(`own_prs = "review", max_per_day = 6, `)),
				Check:  sends(head + `"max_per_day":6,"own_prs":"review"}}`),
			},
			{
				Config: appConfig(env, name, gatedAutoReview(`own_prs = "wait", max_per_day = 6, `)),
				Check:  sends(head + `"max_per_day":6}}`),
			},
			{
				// At wait, a change to another field never sends it.
				Config: appConfig(env, name, gatedAutoReview(`own_prs = "wait", max_per_day = 7, `)),
				Check:  sends(head + `"max_per_day":7}}`),
			},
		},
	})
}

// The plan refuses an own_prs AutoPilot refuses, before anything is sent:
// pass or review without the gate (gate left out is false), and a value
// that isn't wait, pass or review.
func TestApp_autoReviewOwnPRsRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct{ auto, err string }{
		{`{ own_prs = "pass" }`, "own_prs without gate"},
		{`{ can_decide = true, own_prs = "review", ` + everyEvent + ` }`, "own_prs without gate"},
		{`{ can_decide = true, gate = false, own_prs = "pass", ` + everyEvent + ` }`, "own_prs without gate"},
		{`{ can_decide = true, gate = true, own_prs = "approve", ` + everyEvent + ` }`, "value must be one of"},
		{`{ can_decide = true, gate = true, own_prs = "Pass", ` + everyEvent + ` }`, "value must be one of"},
		{`{ can_decide = true, gate = true, own_prs = "", ` + everyEvent + ` }`, "value must be one of"},
		// The gate's own rules still hold beside it.
		{`{ gate = true, own_prs = "pass", ` + everyEvent + ` }`, "gate without can_decide"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{
					Config:      appConfig(env, randName(), "  auto_review = "+c.auto),
					ExpectError: expectErr(c.err),
				},
			},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// own_prs' rule waits for a gate not known yet, which Terraform checks again
// at apply; wait, left out, not known yet or a value its own validator
// refuses needs nothing of the gate.
func TestValidateAutoReviewOwnPRs(t *testing.T) {
	cases := []struct {
		name    string
		own     types.String
		gate    types.Bool
		refused []string
	}{
		{"pass, gate on", types.StringValue("pass"), types.BoolValue(true), nil},
		{"review, gate on", types.StringValue("review"), types.BoolValue(true), nil},
		{"pass, gate not known yet", types.StringValue("pass"), types.BoolUnknown(), nil},
		{"pass, gate left out", types.StringValue("pass"), types.BoolNull(), []string{"own_prs without gate"}},
		{"review, gate left out", types.StringValue("review"), types.BoolNull(), []string{"own_prs without gate"}},
		{"pass, gate off", types.StringValue("pass"), types.BoolValue(false), []string{"own_prs without gate"}},
		{"review, gate off", types.StringValue("review"), types.BoolValue(false), []string{"own_prs without gate"}},
		{"wait, gate left out", types.StringValue("wait"), types.BoolNull(), nil},
		{"wait, gate off", types.StringValue("wait"), types.BoolValue(false), nil},
		{"left out", types.StringNull(), types.BoolNull(), nil},
		{"not known yet", types.StringUnknown(), types.BoolNull(), nil},
		{"a value its validator refuses", types.StringValue("approve"), types.BoolNull(), nil},
	}
	for _, c := range cases {
		m := autoReviewConfig(types.SetNull(types.StringType), types.SetNull(types.StringType))
		m.OwnPRs, m.Gate = c.own, c.gate
		var resp fwresource.ValidateConfigResponse
		validateAutoReviewOwnPRs(m, &resp)
		var got []string
		for _, d := range resp.Diagnostics.Errors() {
			got = append(got, d.Summary())
		}
		if !slices.Equal(got, c.refused) {
			t.Errorf("%s: refused with %q, want %q", c.name, got, c.refused)
		}
	}
}

// The gate not known until apply: the plan waits, and the apply checks
// own_prs then, before anything is sent.
func TestApp_autoReviewOwnPRsWithGateNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(gate bool) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "gate" {
  input = %t
}

resource "autopilot_app" "test" {
  name        = %q
  auto_review = { can_decide = true, gate = terraform_data.gate.output, own_prs = "pass", %s }
}
`, gate, name, everyEvent)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.gate", "true"),
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "pass"),
				),
			},
			{
				Config:      config(false),
				ExpectError: expectErr("own_prs without gate"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// own_prs changed outside Terraform shows as a change, and the apply puts it
// back as the configuration says.
func TestApp_autoReviewOwnPRsChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		config, want, outside string
	}{
		{gatedAutoReview(`own_prs = "pass", `), "pass", "review"},
		{gatedAutoReview(`own_prs = "review", `), "review", "wait"},
		{gatedAutoReview(""), "wait", "pass"},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.AutoReview.OwnPRs = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.OwnPRs != c.want {
							return fmt.Errorf("auto_review = %+v, not put back to own_prs %s", v.AutoReview, c.want)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's own_prs is read into state, so a configuration that sets
// the same plans nothing, and one that leaves it out plans putting it back
// to wait.
func TestApp_importWithAutoReviewOwnPRs(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		AutoReview: &autopilottest.AutoReview{
			Events: []string{"opened", "ready_for_review", "synchronize"}, MaxPerDay: 50, CanDecide: true, Gate: true,
			OwnPRs: "review",
		},
	})
	same := appConfig(env, name, gatedAutoReview(`own_prs = "review", `))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, gatedAutoReview("")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.OwnPRs != "wait" {
						return fmt.Errorf("auto_review = %+v, want own_prs wait", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// A create for a name AutoPilot already holds is told apart by own_prs too,
// since AutoPilot compares it with the other fields: an app that has pass
// differs from a configuration that leaves it out, and is the same as one
// that sets pass (which is still not taken over, as no app is).
func TestApp_autoReviewOwnPRsDecidesWhetherARecordIsTheSame(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		AutoReview: &autopilottest.AutoReview{
			Events: []string{"opened", "ready_for_review", "synchronize"}, MaxPerDay: 50, CanDecide: true, Gate: true,
			OwnPRs: "pass",
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, gatedAutoReview("")),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, gatedAutoReview(`own_prs = "review", `)),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, gatedAutoReview(`own_prs = "pass", `)),
				ExpectError: expectErr("An app with this name already exists ... exactly these values"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 || v.AutoReview == nil || v.AutoReview.OwnPRs != "pass" {
		t.Errorf("the existing app was changed: lock_version %d, auto_review %+v", v.LockVersion, v.AutoReview)
	}
}

// A create that sets own_prs, and a change that puts it back to wait, whose
// answers are lost are sent again and taken as the provider's own.
func TestApp_autoReviewOwnPRsLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, gatedAutoReview(`own_prs = "review", `)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "review"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
						if len(posts) != 2 || posts[0].Status != http.StatusCreated || posts[1].Status != http.StatusOK {
							return fmt.Errorf("want a 201 whose answer was lost, then a 200 for the same create; got %d creates", len(posts))
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, gatedAutoReview("")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK || patches[1].Header.Get("If-Match") != `"1"` {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.OwnPRs != "wait" {
							return fmt.Errorf("auto_review = %+v, want own_prs wait", v.AutoReview)
						}
						return nil
					},
				),
			},
		},
	})
}

// An AutoPilot that predates own_prs takes a gated auto_review that leaves
// it out or sets wait, and plans nothing after, since its answer without the
// field reads as wait. Rolled back past it, AutoPilot reads as wait: a
// configuration that still sets pass is refused, one that takes it out
// applies other changes and plans nothing, and once AutoPilot is rolled
// forward what it kept shows as a change and is put back to wait.
func TestApp_autoReviewOwnPRsWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "auto_review/own_prs")

	older.Store(true)
	for _, auto := range []string{gatedAutoReview(""), gatedAutoReview(`own_prs = "wait", `)} {
		config := appConfig(env, randName(), auto)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{Config: config, PlanOnly: true},
			},
		})
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			// A create that sets it is refused before anything is made.
			Config:      appConfig(env, randName(), gatedAutoReview(`own_prs = "pass", `)),
			ExpectError: expectErr("auto_review ... doesn't know this field"),
		}},
	})

	older.Store(false)
	name := randName()
	config := func(own, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n%s", hcl(dev), gatedAutoReview(own)))
	}
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config(`own_prs = "pass", `, alice)},
			{
				// Rolled back, a configuration that sets it is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config(`own_prs = "pass", `, alice),
				ExpectError: expectErr("auto_review ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as wait, so nothing shows as a
				// change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is put back to wait.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.own_prs", "wait"),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.OwnPRs != "wait" {
							return fmt.Errorf("auto_review = %+v, want own_prs wait", v.AutoReview)
						}
						return nil
					},
				),
			},
			{Config: config("", bob), PlanOnly: true},
		},
	})
}

// The bots tests list, sorted as AutoPilot keeps them: capitals first.
const (
	dependabot = "Dependabot[bot]"
	renovate   = "renovate[bot]"
)

// Bots are none unless set: listed, they read back and plan nothing in any
// order or listed twice; a change to another field keeps them; beside the
// gate and own_prs they need nothing; null or [] is none again and plans
// nothing after; and removing auto_review turns everything off.
func TestApp_autoReviewBotsLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	every := []string{"opened", "ready_for_review", "synchronize"}
	config := func(auto string) string { return appConfig(env, name, auto) }
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
	}
	empty := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(`  auto_review = {}`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "0"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50})
					},
				),
			},
			{
				Config:           config(fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate, dependabot))),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "2"),
					resource.TestCheckTypeSetElemAttr(appRes, "auto_review.bots.*", renovate),
					resource.TestCheckTypeSetElemAttr(appRes, "auto_review.bots.*", dependabot),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, Bots: []string{dependabot, renovate},
						})
					},
				),
			},
			{
				// In another order, or one listed twice, they plan nothing.
				Config:           config(fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(dependabot, renovate, dependabot))),
				ConfigPlanChecks: empty,
			},
			{
				// A change to another field sends them too.
				Config:           config(fmt.Sprintf(`  auto_review = { bots = %s, max_per_day = 10 }`, hcl(renovate))),
				ConfigPlanChecks: update,
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{
						Events: []string{"opened", "ready_for_review"}, MaxPerDay: 10, Bots: []string{renovate},
					})
				},
			},
			{
				// Beside the gate and own_prs, which they don't change.
				Config:           config(gatedAutoReview(fmt.Sprintf(`own_prs = "review", bots = %s, `, hcl(renovate)))),
				ConfigPlanChecks: update,
				Check: func(*terraform.State) error {
					return env.checkAutoReview(t, name, &client.AutoReview{
						Events: every, MaxPerDay: 50, CanDecide: true, Gate: true, OwnPRs: "review", Bots: []string{renovate},
					})
				},
			},
			{
				// null is the default, none.
				Config:           config(gatedAutoReview(`bots = null, `)),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "0"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{Events: every, MaxPerDay: 50, CanDecide: true, Gate: true})
					},
				),
			},
			{
				// [] is the same as null, and as leaving it out.
				Config:           config(gatedAutoReview(`bots = [], `)),
				ConfigPlanChecks: empty,
			},
			{
				Config:           config(gatedAutoReview("")),
				ConfigPlanChecks: empty,
			},
			{
				Config: config(fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(dependabot))),
			},
			{
				Config:           config(""),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// Bots are sent sorted and each once, and only when there are some: an
// auto_review with none, left out or [], sends no bots field, so an
// AutoPilot that predates the field still takes it.
func TestApp_autoReviewBotsSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	lastBody := func() string {
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		return mustJSON(t, requestBody(t, patches[len(patches)-1]))
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  auto_review = { bots = [] }`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					auto, _ := requestBody(t, post)["auto_review"].(map[string]any)
					if _, sent := auto["bots"]; sent || auto == nil {
						return fmt.Errorf("auto_review = %v, want it without bots", auto)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate, dependabot))),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"bots":["` + dependabot + `","` + renovate + `"],"can_decide":false,` +
						`"can_decide_own_pr":false,"events":["opened","ready_for_review"],"max_per_day":50}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { max_per_day = 10 }`),
				Check: func(*terraform.State) error {
					want := `{"auto_review":{"approve_up_to":null,"can_decide":false,"can_decide_own_pr":false,` +
						`"events":["opened","ready_for_review"],"max_per_day":10}}`
					if got := lastBody(); got != want {
						return fmt.Errorf("body = %s, want %s", got, want)
					}
					return nil
				},
			},
		},
	})
}

// The plan refuses what AutoPilot refuses in bots, before anything is sent:
// a login that isn't an App's slug and [bot], two that differ only in case,
// and more than 20.
func TestApp_autoReviewBotsRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	var many []string
	for i := range 21 {
		many = append(many, fmt.Sprintf("bot-%02d[bot]", i))
	}
	cases := []struct{ bots, err string }{
		{hcl("renovate"), "must be a bot's exact login"},
		{hcl("Copilot"), "must be a bot's exact login"},
		{hcl("renovate[BOT]"), "must be a bot's exact login"},
		{hcl("*[bot]"), "must be a bot's exact login"},
		{hcl("[bot]"), "must be a bot's exact login"},
		{hcl("-renovate[bot]"), "must be a bot's exact login"},
		{hcl("reno_vate[bot]"), "must be a bot's exact login"},
		{hcl(" renovate[bot]"), "must be a bot's exact login"},
		{hcl(strings.Repeat("a", 101) + "[bot]"), "must be a bot's exact login"},
		{hcl(renovate, "Renovate[bot]"), "Repeated bots"},
		{hcl(many...), "set must contain at most 20 elements"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{
					Config:      appConfig(env, randName(), "  auto_review = { bots = "+c.bots+" }"),
					ExpectError: expectErr(c.err),
				},
			},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// botLoginPattern is AutoPilot's own rule for a bot an app may list: an
// App's slug, a letter or digit then letters, digits and -, at most 100,
// and [bot].
func TestBotLoginPattern(t *testing.T) {
	good := []string{
		"renovate[bot]", "dependabot[bot]", "Dependabot[bot]", "github-actions[bot]", "a[bot]", "0[bot]", "a-[bot]",
		"a--b[bot]", strings.Repeat("a", 100) + "[bot]",
	}
	for _, s := range good {
		if !botLoginPattern.MatchString(s) {
			t.Errorf("%q refused", s)
		}
	}
	bad := []string{
		"", "renovate", "Copilot", "[bot]", "-a[bot]", "a_b[bot]", "a.b[bot]", "a b[bot]", "*[bot]", "a*[bot]",
		"renovate[BOT]", "renovate[Bot]", "renovate[bot] ", " renovate[bot]", "renovate[bot]\n", "renovate[bot][bot]",
		"renovate(bot)", "renovate[bot]x", strings.Repeat("a", 101) + "[bot]", "renovaté[bot]",
	}
	for _, s := range bad {
		if botLoginPattern.MatchString(s) {
			t.Errorf("%q taken", s)
		}
	}
}

// AutoPilot refuses its own App's bot once GitHub has named the App to it,
// which the plan can't know: the refusal names the field and says why.
func TestApp_autoReviewBotsOwnAppRefusedByAutoPilot(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	env.fake.SetOwnAppSlug("autopilot-example")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config:      appConfig(env, randName(), fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate, "autopilot-example[bot]"))),
			ExpectError: expectErr("Error creating AutoPilot app ... is AutoPilot's own App, whose pull requests own_prs decides"),
		}},
	})
	if v := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(v) != 1 || v[0].Status != http.StatusUnprocessableEntity {
		t.Errorf("want one create, refused; got %d", len(v))
	}
}

// Bots not known until apply: the plan waits, and the apply checks them
// then, before anything is sent.
func TestApp_autoReviewBotsNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(bots string) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "bots" {
  input = %s
}

resource "autopilot_app" "test" {
  name        = %q
  auto_review = { bots = terraform_data.bots.output }
}
`, bots, name)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(hcl(renovate)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "1"),
					func(*terraform.State) error {
						return env.checkAutoReview(t, name, &client.AutoReview{
							Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, Bots: []string{renovate},
						})
					},
				),
			},
			{
				Config:      config(hcl(renovate, "Renovate[bot]")),
				ExpectError: expectErr("Repeated bots"),
			},
			{
				Config:      config(hcl("renovate")),
				ExpectError: expectErr("must be a bot's exact login"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// Bots changed outside Terraform show as a change, and the apply puts them
// back as the configuration says.
func TestApp_autoReviewBotsChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		config  string
		outside func(v *autopilottest.AppView)
		want    []string
	}{
		{
			`  auto_review = {}`,
			func(v *autopilottest.AppView) { v.AutoReview.Bots = []string{"github-actions[bot]"} },
			nil,
		},
		{
			fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate)),
			func(v *autopilottest.AppView) { v.AutoReview.Bots = []string{renovate, "github-actions[bot]"} },
			[]string{renovate},
		},
		{
			fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate)),
			func(v *autopilottest.AppView) { v.AutoReview.Bots = []string{"Renovate[bot]"} },
			[]string{renovate},
		},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() { env.fake.ChangeAppOutOfBand(name, c.outside) },
					Config:    config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || !slices.Equal(v.AutoReview.Bots, c.want) {
							return fmt.Errorf("auto_review = %+v, not put back", v.AutoReview)
						}
						return nil
					},
				},
				{Config: config, PlanOnly: true},
			},
		})
	}
}

// An imported app's bots are read into state, so a configuration that lists
// the same in another order plans nothing, and one that lists none takes
// them away.
func TestApp_importWithAutoReviewBots(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name:       name,
		AutoReview: &autopilottest.AutoReview{Events: []string{"opened"}, MaxPerDay: 50, Bots: []string{dependabot, renovate}},
	})
	same := appConfig(env, name, fmt.Sprintf(`  auto_review = { events = ["opened"], bots = %s }`, hcl(renovate, dependabot)))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { events = ["opened"] }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview == nil || len(v.AutoReview.Bots) != 0 {
						return fmt.Errorf("auto_review = %+v, want no bots", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// A create for a name AutoPilot already holds is told apart by the bots
// too, since AutoPilot compares them with the other fields.
func TestApp_autoReviewBotsDecidesWhetherARecordIsTheSame(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name:       name,
		AutoReview: &autopilottest.AutoReview{Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, Bots: []string{renovate}},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, `  auto_review = {}`),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate, dependabot))),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate))),
				ExpectError: expectErr("An app with this name already exists ... exactly these values"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 || v.AutoReview == nil || !slices.Equal(v.AutoReview.Bots, []string{renovate}) {
		t.Errorf("the existing app was changed: lock_version %d, auto_review %+v", v.LockVersion, v.AutoReview)
	}
}

// A create that lists bots, and a change that takes them away, whose answers
// are lost are sent again and taken as the provider's own.
func TestApp_autoReviewBotsLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate))),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "1"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
						if len(posts) != 2 || posts[0].Status != http.StatusCreated || posts[1].Status != http.StatusOK {
							return fmt.Errorf("want a 201 whose answer was lost, then a 200 for the same create; got %d creates", len(posts))
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, `  auto_review = {}`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "0"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK || patches[1].Header.Get("If-Match") != `"1"` {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						if v, _ := env.fake.App(name); v.AutoReview == nil || len(v.AutoReview.Bots) != 0 {
							return fmt.Errorf("auto_review = %+v, want no bots", v.AutoReview)
						}
						return nil
					},
				),
			},
		},
	})
}

// An AutoPilot that predates bots takes an auto_review that lists none, left
// out or [], and plans nothing after, since its answer without the field
// reads as none. Rolled back past it, AutoPilot reads as listing none: a
// configuration that still lists some is refused, one that takes them out
// applies other changes and plans nothing, and once AutoPilot is rolled
// forward what it kept shows as a change and is taken away.
func TestApp_autoReviewBotsWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "auto_review/bots")

	older.Store(true)
	for _, auto := range []string{`  auto_review = {}`, `  auto_review = { bots = [] }`, `  auto_review = { bots = null }`} {
		config := appConfig(env, randName(), auto)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{Config: config, PlanOnly: true},
			},
		})
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			// A create that lists some is refused before anything is made.
			Config:      appConfig(env, randName(), fmt.Sprintf(`  auto_review = { bots = %s }`, hcl(renovate))),
			ExpectError: expectErr("auto_review ... doesn't know this field"),
		}},
	})

	older.Store(false)
	name := randName()
	config := func(bots, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n  auto_review = { %s }", hcl(dev), bots))
	}
	listed := "bots = " + hcl(renovate)
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config(listed, alice)},
			{
				// Rolled back, a configuration that lists some is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config(listed, alice),
				ExpectError: expectErr("auto_review ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as listing none, so nothing shows
				// as a change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "0"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is taken away.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.bots.#", "0"),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || len(v.AutoReview.Bots) != 0 {
							return fmt.Errorf("auto_review = %+v, want no bots", v.AutoReview)
						}
						return nil
					},
				),
			},
			{Config: config("", bob), PlanOnly: true},
		},
	})
}

// validRepo is AutoPilot's own rule for a repository an app's reviews also
// read: owner/name, the owner letters, digits and -, at most 39, the name
// letters, digits, ., _ and -, at most 100, and not dots alone.
func TestValidRepo(t *testing.T) {
	good := []string{
		"example-org/terraform-modules", "Example-Org/Terraform-Modules", "a/b", "0/0", "-/x", "a-/x", "x/-", "x/_",
		"x/.github", "x/a.", "x/.a", "x/..a", "x/a..b", "x/a.b.c",
		strings.Repeat("o", 39) + "/" + strings.Repeat("n", 100),
	}
	for _, s := range good {
		if !validRepo(s) {
			t.Errorf("%q refused", s)
		}
	}
	bad := []string{
		"", "example-org", "example-org/", "/modules", "/", "example-org/a/b", "example-org//b", "example_org/modules",
		"example.org/modules", "example org/modules", "example-org/a b", "example-org/a+b", "example-org/a@b",
		"example-org/.", "example-org/..", "example-org/...", strings.Repeat("o", 40) + "/n",
		"o/" + strings.Repeat("n", 101), " example-org/modules", "example-org/modules ", "example-org/modules\n",
		"example-org/modulé", "Kelvin/modules", "example-org/modules\x00",
	}
	for _, s := range bad {
		if validRepo(s) {
			t.Errorf("%q taken", s)
		}
	}
}

// alsoReadsRepoValidator refuses a repository AutoPilot would refuse, and
// waits for one not known yet.
func TestAlsoReadsRepoValidator(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		value   types.String
		refused bool
	}{
		{types.StringValue("example-org/terraform-modules"), false},
		{types.StringNull(), false},
		{types.StringUnknown(), false},
		{types.StringValue("example-org"), true},
		{types.StringValue("example-org/.."), true},
		{types.StringValue("example_org/modules"), true},
	}
	for _, c := range cases {
		req := validator.StringRequest{Path: path.Root("review_also_reads"), ConfigValue: c.value}
		var resp validator.StringResponse
		alsoReadsRepoValidator{}.ValidateString(ctx, req, &resp)
		if resp.Diagnostics.HasError() != c.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", c.value, resp.Diagnostics.HasError(), c.refused, resp.Diagnostics)
		}
	}
}

// tfStrings is a set of strings as Terraform holds it; a nil value is one not
// known yet.
func tfStrings(values ...*string) tftypes.Value {
	typ := tftypes.Set{ElementType: tftypes.String}
	elems := make([]tftypes.Value, 0, len(values))
	for _, v := range values {
		if v == nil {
			elems = append(elems, tftypes.NewValue(tftypes.String, tftypes.UnknownValue))
		} else {
			elems = append(elems, tftypes.NewValue(tftypes.String, *v))
		}
	}
	return tftypes.NewValue(typ, elems)
}

// known strings, for tfStrings.
func ks(values ...string) []*string {
	out := make([]*string, 0, len(values))
	for i := range values {
		out = append(out, &values[i])
	}
	return out
}

var (
	nullStrings    = tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, nil)
	unknownStrings = tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, tftypes.UnknownValue)
)

// validateApp asks the provider's own validation, the attribute validators
// and ValidateConfig alike, about an app with these repos and
// review_also_reads, and returns the summaries of the errors it gives.
func validateApp(t *testing.T, repos, alsoReads tftypes.Value) []string {
	t.Helper()
	ctx := context.Background()
	var sresp fwresource.SchemaResponse
	NewAppResource().Schema(ctx, fwresource.SchemaRequest{}, &sresp)
	objType, ok := sresp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("the app's schema isn't an object")
	}
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	vals["name"] = tftypes.NewValue(tftypes.String, "infrastructure")
	vals["repos"], vals["review_also_reads"] = repos, alsoReads
	config, err := tfprotov6.NewDynamicValue(objType, tftypes.NewValue(objType, vals))
	if err != nil {
		t.Fatal(err)
	}
	server := providerserver.NewProtocol6(New("test")())()
	resp, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: "autopilot_app", Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			out = append(out, d.Summary)
		}
	}
	return out
}

// The plan refuses what AutoPilot refuses in review_also_reads: a repository
// it can't take, more than 5, two that differ only in case, and, beside the
// app's repositories, one of them or one of another owner, in any case. It
// waits while repos, or one of them, isn't known yet, and skips a repository
// to read that isn't.
func TestReviewAlsoReads_Validation(t *testing.T) {
	own := tfStrings(ks("example-org/infra", "other/thing")...)
	var six []string
	for i := range 6 {
		six = append(six, fmt.Sprintf("example-org/modules-%d", i))
	}
	cases := []struct {
		name             string
		repos, alsoReads tftypes.Value
		want             string
	}{
		{"none", own, nullStrings, ""},
		{"empty", own, tfStrings(), ""},
		{"empty, with no repos", nullStrings, tfStrings(), ""},
		{"a neighbor", own, tfStrings(ks("example-org/terraform-modules")...), ""},
		{"a neighbor of each owner", own, tfStrings(ks("example-org/terraform-modules", "other/.github")...), ""},
		{"the owner in another case", own, tfStrings(ks("EXAMPLE-ORG/terraform-modules", "Other/modules")...), ""},
		{"five", own, tfStrings(ks(six[:5]...)...), ""},
		{"six", own, tfStrings(ks(six...)...), "Invalid Attribute Value"},
		{"one it owns", own, tfStrings(ks("example-org/infra")...), "Repository the app owns"},
		{"one it owns, in another case", own, tfStrings(ks("Example-Org/INFRA")...), "Repository the app owns"},
		{"another owner", own, tfStrings(ks("example-org/modules", "third/modules")...), "Repository of another owner"},
		{"no repos", nullStrings, tfStrings(ks("example-org/modules")...), "Repository of another owner"},
		{"repos empty", tfStrings(), tfStrings(ks("example-org/modules")...), "Repository of another owner"},
		{"case only", own, tfStrings(ks("example-org/modules", "Example-Org/Modules")...), "Repeated repositories"},
		{"not owner/name", own, tfStrings(ks("example-org")...), "Invalid repository"},
		{"dots alone", own, tfStrings(ks("example-org/..")...), "Invalid repository"},
		{"a name too long", own, tfStrings(ks("example-org/" + strings.Repeat("n", 101))...), "Invalid repository"},
		// Not known yet: repos waits; one repository to read is skipped.
		{"repos not known yet", unknownStrings, tfStrings(ks("third/modules")...), ""},
		{"one of repos not known yet", tfStrings(append(ks("example-org/infra"), nil)...), tfStrings(ks("third/modules")...), ""},
		{"one to read not known yet", own, tfStrings(append(ks("example-org/modules"), nil)...), ""},
		{"one to read not known yet, one of another owner", own, tfStrings(append(ks("third/modules"), nil)...), "Repository of another owner"},
		{"none known yet", own, unknownStrings, ""},
	}
	for _, c := range cases {
		got := validateApp(t, c.repos, c.alsoReads)
		switch {
		case c.want == "" && len(got) > 0:
			t.Errorf("%s: refused with %q", c.name, got)
		case c.want != "" && !slices.Contains(got, c.want):
			t.Errorf("%s: errors %q, want %q", c.name, got, c.want)
		}
	}
}

// A refusal AutoPilot names review_also_reads in points at the attribute.
func TestAttributeFor_ReviewAlsoReads(t *testing.T) {
	for _, pointer := range []string{"/review_also_reads", "/review_also_reads/3"} {
		if got := attributeFor(pointer, appAPIFields); got != "review_also_reads" {
			t.Errorf("%s: attribute %q", pointer, got)
		}
	}
}

// alsoReadsRepos is an app's own repository and another of the same owner
// for its reviews to read: made up for the fake, and from the live
// AutoPilot's repositories for a live run. ok is false when a live run has
// no two of one owner.
func (e *testEnv) alsoReadsRepos() (own, neighbor string, ok bool) {
	repos, have := e.liveRepos(2)
	if !have || !strings.EqualFold(repoOwner(repos[0]), repoOwner(repos[1])) {
		return "", "", false
	}
	return repos[0], repos[1], true
}

// checkAlsoReads checks what AutoPilot holds for the app's reviews to read.
func (e *testEnv) checkAlsoReads(t *testing.T, name string, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		a, err := e.apiClient(t).GetApp(context.Background(), name)
		if err != nil {
			return err
		}
		// None is [] from AutoPilot and no values here; Equal takes them as one.
		if !slices.Equal(a.ReviewAlsoReads, want) {
			return fmt.Errorf("AutoPilot holds review_also_reads %q, want %q", a.ReviewAlsoReads, want)
		}
		return nil
	}
}

// What reviews also read is none unless set; set, changed (in case alone
// too) and removed, AutoPilot holds what the configuration says, and the
// plan after each shows nothing. [] is the same as none at AutoPilot.
func TestApp_reviewAlsoReadsLifecycle(t *testing.T) {
	env := newTestEnv(t)
	own, neighbor, ok := env.alsoReadsRepos()
	if !ok {
		t.Skipf("%s names no two repositories of one owner", envAccRepos)
	}
	name := randName()
	upper := strings.ToUpper(neighbor)
	config := func(also string) string {
		return appConfig(env, name, fmt.Sprintf("  repos = %s\n%s", hcl(own), also))
	}
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_also_reads.#"),
					env.checkAlsoReads(t, name),
				),
			},
			{
				Config:           config(fmt.Sprintf("  review_also_reads = %s", hcl(neighbor))),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_also_reads.#", "1"),
					resource.TestCheckTypeSetElemAttr(appRes, "review_also_reads.*", neighbor),
					env.checkAlsoReads(t, name, neighbor),
				),
			},
			{
				// A change of case alone is a change, kept as sent.
				Config:           config(fmt.Sprintf("  review_also_reads = %s", hcl(upper))),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckTypeSetElemAttr(appRes, "review_also_reads.*", upper),
					env.checkAlsoReads(t, name, upper),
				),
			},
			{
				// Removed, it is taken away.
				Config:           config(""),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_also_reads.#"),
					env.checkAlsoReads(t, name),
				),
			},
			{
				Config: config("  review_also_reads = []"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_also_reads.#", "0"),
					env.checkAlsoReads(t, name),
				),
			},
		},
	})
}

// What reviews also read is sent sorted and each once, only when it changed
// and lists some, and as [] when some are removed: never when it lists none,
// left out or [], so an AutoPilot that predates the field still takes the
// app. Moving to another owner
// sends repos and review_also_reads in one write, and a configuration that
// would leave one of another owner is refused at plan, with nothing sent.
func TestApp_reviewAlsoReadsSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, dev := randName(), randLogin()
	path := "/v1/admin/apps/" + name
	lastPatch := func() map[string]any {
		patches := env.fake.RequestsMatching(http.MethodPatch, path)
		if len(patches) == 0 {
			return nil
		}
		return requestBody(t, patches[len(patches)-1])
	}
	sent := func(want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if got := mustJSON(t, lastPatch()); got != want {
				return fmt.Errorf("the change sent %s, want %s", got, want)
			}
			return nil
		}
	}
	config := func(repos, also, devs string) string {
		body := "  repos = " + repos
		if also != "" {
			body += "\n  review_also_reads = " + also
		}
		if devs != "" {
			body += "\n  developers = " + devs
		}
		return appConfig(env, name, body)
	}
	infra := hcl("example-org/infra")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: config(infra, "", ""),
				Check: func(*terraform.State) error {
					post := requestBody(t, env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0])
					if _, ok := post["review_also_reads"]; ok {
						return fmt.Errorf("the create sent review_also_reads: %v", post)
					}
					return nil
				},
			},
			{
				Config: config(infra, hcl("example-org/zeta", "Example-Org/modules"), ""),
				Check:  sent(`{"review_also_reads":["Example-Org/modules","example-org/zeta"]}`),
			},
			{
				// In another order, or one listed twice, it plans nothing.
				Config: config(infra, hcl("example-org/zeta", "Example-Org/modules", "example-org/zeta"), ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Another change doesn't send it.
				Config: config(infra, hcl("Example-Org/modules", "example-org/zeta"), hcl(dev)),
				Check:  sent(fmt.Sprintf(`{"developers":[%q]}`, dev)),
			},
			{
				// Moving the app to another owner and leaving them behind is
				// refused before anything is sent.
				Config:      config(hcl("other/thing"), hcl("Example-Org/modules", "example-org/zeta"), hcl(dev)),
				ExpectError: expectErr("Repository of another owner"),
			},
			{
				Config: config(hcl("other/thing"), hcl("other/modules"), hcl(dev)),
				Check:  sent(`{"repos":["other/thing"],"review_also_reads":["other/modules"]}`),
			},
			{
				Config: config(hcl("other/thing"), "", hcl(dev)),
				Check: resource.ComposeAggregateTestCheckFunc(
					sent(`{"review_also_reads":[]}`),
					resource.TestCheckNoResourceAttr(appRes, "review_also_reads.#"),
				),
			},
			{
				// Left out, it is never sent again.
				Config: config(hcl("other/thing"), "", ""),
				Check:  sent(`{"developers":[]}`),
			},
			{
				// Nor is [], which is none too.
				Config: config(hcl("other/thing"), "[]", hcl(dev)),
				Check: resource.ComposeAggregateTestCheckFunc(
					sent(fmt.Sprintf(`{"developers":[%q]}`, dev)),
					resource.TestCheckResourceAttr(appRes, "review_also_reads.#", "0"),
				),
			},
		},
	})
	if n := len(env.fake.RequestsMatching(http.MethodPatch, path)); n != 6 {
		t.Errorf("%d changes were sent, want 6", n)
	}

	// A create that lists none doesn't send it.
	empty := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, empty, fmt.Sprintf("  repos = %s\n  review_also_reads = []", infra)),
			Check: func(*terraform.State) error {
				for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
					if body := requestBody(t, r); body["name"] == empty {
						if _, ok := body["review_also_reads"]; ok {
							return fmt.Errorf("the create sent review_also_reads: %v", body)
						}
					}
				}
				return nil
			},
		}},
	})

	// A create that sets it sends it.
	other := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, other, fmt.Sprintf("  repos = %s\n  review_also_reads = %s", infra, hcl("example-org/zeta", "example-org/modules"))),
			Check: func(*terraform.State) error {
				for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
					if body := requestBody(t, r); body["name"] == other {
						if got := mustJSON(t, body["review_also_reads"]); got != `["example-org/modules","example-org/zeta"]` {
							return fmt.Errorf("the create sent review_also_reads %s", got)
						}
						return nil
					}
				}
				return fmt.Errorf("no create for %s", other)
			},
		}},
	})
}

// The plan refuses what AutoPilot refuses in review_also_reads, before
// anything is sent.
func TestApp_reviewAlsoReadsRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	var six []string
	for i := range 6 {
		six = append(six, fmt.Sprintf("example-org/modules-%d", i))
	}
	infra := "  repos = " + hcl("example-org/infra") + "\n"
	cases := []struct{ body, err string }{
		{infra + "  review_also_reads = " + hcl("example-org/infra"), "Repository the app owns ... already read"},
		{infra + "  review_also_reads = " + hcl("EXAMPLE-ORG/Infra"), "Repository the app owns"},
		{infra + "  review_also_reads = " + hcl("other/modules"), "Repository of another owner ... same GitHub App installation"},
		{"  review_also_reads = " + hcl("example-org/modules"), "Repository of another owner ... owns no repository"},
		{"  repos = []\n  review_also_reads = " + hcl("example-org/modules"), "Repository of another owner ... owns no repository"},
		{infra + "  review_also_reads = " + hcl(six...), "set must contain at most 5 elements"},
		{infra + "  review_also_reads = " + hcl("example-org/modules", "Example-Org/Modules"), "Repeated repositories"},
		{infra + "  review_also_reads = " + hcl("example-org"), "Invalid repository"},
		{infra + "  review_also_reads = " + hcl("example-org/.."), "Invalid repository ... not dots alone"},
		{infra + "  review_also_reads = " + hcl("example_org/modules"), "Invalid repository"},
		{infra + "  review_also_reads = " + hcl("example-org/a/b"), "Invalid repository"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{{Config: appConfig(env, randName(), c.body), ExpectError: expectErr(c.err)}},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// repos not known until apply: the plan waits, and the apply checks what
// reviews also read beside them then, before anything is sent.
func TestApp_reviewAlsoReadsWithReposNotKnownYet(t *testing.T) {
	env := newTestEnv(t)
	own, neighbor, ok := env.alsoReadsRepos()
	if !ok {
		t.Skipf("%s names no two repositories of one owner", envAccRepos)
	}
	name := randName()
	config := func(repos string) string {
		return env.providerConfig() + fmt.Sprintf(`
resource "terraform_data" "repos" {
  input = %s
}

resource "autopilot_app" "test" {
  name              = %q
  repos             = terraform_data.repos.output
  review_also_reads = %s
}
`, repos, name, hcl(neighbor))
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(hcl(own)),
				Check:  env.checkAlsoReads(t, name, neighbor),
			},
			{
				// The app's repositories turn out to be of another owner.
				Config:      config(hcl("unrelated-owner-for-tests/repo")),
				ExpectError: expectErr("Repository of another owner"),
			},
		},
	})
	if env.fake != nil {
		if patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name); len(patches) != 0 {
			t.Errorf("%d changes were sent", len(patches))
		}
	}
}

// What reviews also read, changed outside Terraform, shows as a change, and
// the apply puts it back as the configuration says: as [] when the
// configuration leaves it out.
func TestApp_reviewAlsoReadsChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		also    string
		outside []string
		want    []string
	}{
		{"", []string{"example-org/modules"}, []string{}},
		{"  review_also_reads = " + hcl("example-org/modules"), []string{"example-org/modules", "example-org/zeta"}, []string{"example-org/modules"}},
		{"  review_also_reads = " + hcl("example-org/modules"), []string{"Example-Org/Modules"}, []string{"example-org/modules"}},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, "  repos = "+hcl("example-org/infra")+"\n"+c.also)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.ReviewAlsoReads = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); !slices.Equal(v.ReviewAlsoReads, c.want) {
							return fmt.Errorf("review_also_reads = %q, not put back", v.ReviewAlsoReads)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's review_also_reads is read into state, so a configuration
// that lists the same in another order plans nothing.
func TestApp_importWithReviewAlsoReads(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name, Repos: []string{"example-org/infra"}, ReviewAlsoReads: []string{"example-org/zeta", "example-org/modules"},
	})
	same := appConfig(env, name, fmt.Sprintf("  repos = %s\n  review_also_reads = %s",
		hcl("example-org/infra"), hcl("example-org/modules", "example-org/zeta")))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A refusal only AutoPilot can make, such as a repository outside what its
// apps may reach, is reported at review_also_reads.
func TestApp_reviewAlsoReadsRefusedByAutoPilot(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	env.fake.RespondNext(http.MethodPost, "/v1/admin/apps", http.StatusUnprocessableEntity, "application/json",
		`{"error":"invalid_attribute","code":"invalid_attribute","field":"/review_also_reads/0",`+
			`"message":"apps here may not reach that repository"}`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, randName(), fmt.Sprintf("  repos = %s\n  review_also_reads = %s",
				hcl("example-org/infra"), hcl("example-org/modules"))),
			ExpectError: expectErr("Error creating AutoPilot app ... review_also_reads = ... may not reach that repository"),
		}},
	})
}

// update is a plan check that the app changes in place.
var update = resource.ConfigPlanChecks{
	PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
}

// noChange is a plan check that nothing changes.
var noChange = resource.ConfigPlanChecks{
	PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
}

// The daily cap is on unless set: left out, it reads back true and plans
// nothing; false reads back false and plans nothing; a change to another
// field keeps it off, and max_per_day is kept while it is off; true, or left
// out, turns it back on and plans nothing after; and removing auto_review
// turns everything off.
func TestApp_autoReviewDailyCapLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(auto string) string { return appConfig(env, name, "  auto_review = "+auto) }
	check := func(dailyCap string, want client.AutoReview) resource.TestCheckFunc {
		want.Events = []string{"opened", "ready_for_review"}
		return resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(appRes, "auto_review.daily_cap", dailyCap),
			func(*terraform.State) error { return env.checkAutoReview(t, name, &want) },
		)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{Config: config(`{}`), Check: check("true", client.AutoReview{MaxPerDay: 50})},
			{Config: config(`{}`), ConfigPlanChecks: noChange},
			{
				Config:           config(`{ daily_cap = false }`),
				ConfigPlanChecks: update,
				Check:            check("false", client.AutoReview{MaxPerDay: 50, DailyCap: new(false)}),
			},
			{Config: config(`{ daily_cap = false }`), ConfigPlanChecks: noChange},
			{
				// A change to another field keeps it off, and max_per_day is
				// kept beside it.
				Config: config(`{ daily_cap = false, max_per_day = 10 }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_day", "10"),
					check("false", client.AutoReview{MaxPerDay: 10, DailyCap: new(false)}),
				),
			},
			{
				// false back to true.
				Config:           config(`{ daily_cap = true, max_per_day = 10 }`),
				ConfigPlanChecks: update,
				Check:            check("true", client.AutoReview{MaxPerDay: 10}),
			},
			{
				// Left out is true, its default.
				Config:           config(`{ max_per_day = 10 }`),
				ConfigPlanChecks: noChange,
			},
			{
				Config:           config(`{ daily_cap = false, max_per_day = 10 }`),
				ConfigPlanChecks: update,
				Check:            check("false", client.AutoReview{MaxPerDay: 10, DailyCap: new(false)}),
			},
			{
				// Taken out of the configuration, it goes back to true.
				Config:           config(`{ max_per_day = 10 }`),
				ConfigPlanChecks: update,
				Check:            check("true", client.AutoReview{MaxPerDay: 10}),
			},
			{Config: config(`{ max_per_day = 10 }`), PlanOnly: true},
			{
				Config:           appConfig(env, name, ""),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// The daily cap is sent only when off, as false: a create and a change that
// turn it off send it, a change to another field while it is off sends it
// again, and one that turns it on leaves it out, never sending true, so an
// AutoPilot that predates the field still takes an app without it.
func TestApp_autoReviewDailyCapSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	lastBody := func() string {
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		return mustJSON(t, requestBody(t, patches[len(patches)-1]))
	}
	const head = `{"approve_up_to":null,"can_decide":false,"can_decide_own_pr":false,`
	const events = `"events":["opened","ready_for_review"]`
	expectBody := func(want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if got := lastBody(); got != want {
				return fmt.Errorf("body = %s, want %s", got, want)
			}
			return nil
		}
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  auto_review = { daily_cap = false }`),
				Check: func(*terraform.State) error {
					post := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")[0]
					want := head + `"daily_cap":false,` + events + `,"max_per_day":50}`
					if got := mustJSON(t, requestBody(t, post)["auto_review"]); got != want {
						return fmt.Errorf("auto_review = %s, want %s", got, want)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, name, `  auto_review = { daily_cap = false, max_per_day = 5 }`),
				Check:  expectBody(`{"auto_review":` + head + `"daily_cap":false,` + events + `,"max_per_day":5}}`),
			},
			{
				Config: appConfig(env, name, `  auto_review = { daily_cap = true, max_per_day = 5 }`),
				Check:  expectBody(`{"auto_review":` + head + events + `,"max_per_day":5}}`),
			},
			{
				// With the cap on, a change to another field never sends it.
				Config: appConfig(env, name, `  auto_review = { max_per_day = 6 }`),
				Check:  expectBody(`{"auto_review":` + head + events + `,"max_per_day":6}}`),
			},
		},
	})
	// A create that leaves it out never sends it.
	other := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, other, `  auto_review = { daily_cap = true }`),
			Check: func(*terraform.State) error {
				for _, post := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
					body := requestBody(t, post)
					if body["name"] != other {
						continue
					}
					if auto, _ := body["auto_review"].(map[string]any); auto == nil || auto["daily_cap"] != nil {
						return fmt.Errorf("auto_review = %v, want no daily_cap", body["auto_review"])
					}
				}
				return nil
			},
		}},
	})
}

// The daily cap turned on or off outside Terraform shows as a change, and
// the apply puts it back as the configuration says.
func TestApp_autoReviewDailyCapChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		config     string
		outsideOff bool
	}{
		{`  auto_review = { daily_cap = false }`, false},
		{`  auto_review = {}`, true},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.AutoReview.DailyCapOff = c.outsideOff })
					},
					Config:           config,
					ConfigPlanChecks: update,
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.DailyCapOff == c.outsideOff {
							return fmt.Errorf("auto_review = %+v, not put back", v.AutoReview)
						}
						return nil
					},
				},
				{Config: config, PlanOnly: true},
			},
		})
	}
}

// An imported app's daily cap is read into state, so a configuration that
// turns it off plans nothing, and one that leaves it out plans turning it
// back on.
func TestApp_importWithAutoReviewDailyCap(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name:       name,
		AutoReview: &autopilottest.AutoReview{Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, DailyCapOff: true},
	})
	same := appConfig(env, name, `  auto_review = { daily_cap = false }`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{Config: same, ConfigPlanChecks: noChange},
			{
				Config:           appConfig(env, name, `  auto_review = {}`),
				ConfigPlanChecks: update,
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.DailyCapOff {
						return fmt.Errorf("auto_review = %+v, want the daily cap on", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// An AutoPilot that predates the daily cap takes auto_review that leaves it
// out or sets it to true, and plans nothing after, since its answer without
// the field reads as on. Rolled back past it, AutoPilot reads as the cap on:
// a configuration that still turns it off is refused, one that takes it out
// applies other changes and plans nothing, and once AutoPilot is rolled
// forward what it kept shows as a change and is put back on.
func TestApp_autoReviewDailyCapWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "auto_review/daily_cap")

	older.Store(true)
	for _, auto := range []string{`  auto_review = {}`, `  auto_review = { daily_cap = true }`} {
		config := appConfig(env, randName(), auto)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config, Check: resource.TestCheckResourceAttr(appRes, "auto_review.daily_cap", "true")},
				{Config: config, PlanOnly: true},
			},
		})
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			// A create that turns it off is refused before anything is made.
			Config:      appConfig(env, randName(), `  auto_review = { daily_cap = false }`),
			ExpectError: expectErr("auto_review ... doesn't know this field"),
		}},
	})

	older.Store(false)
	name := randName()
	config := func(dailyCap, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n  auto_review = { %s }", hcl(dev), dailyCap))
	}
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config("daily_cap = false", alice)},
			{
				// Rolled back, a configuration that turns it off is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config("daily_cap = false", alice),
				ExpectError: expectErr("auto_review ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as having it on, so nothing shows
				// as a change.
				Config:           config("", alice),
				ConfigPlanChecks: noChange,
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.daily_cap", "true"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is put back on.
				PreConfig:        func() { older.Store(false) },
				Config:           config("", bob),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.daily_cap", "true"),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.DailyCapOff {
							return fmt.Errorf("auto_review = %+v, want the daily cap on", v.AutoReview)
						}
						return nil
					},
				),
			},
			{Config: config("", bob), PlanOnly: true},
		},
	})
}

// max_per_pr is AutoPilot's default unless set: left out, it reads back the
// default and plans nothing; set, it reads back and plans nothing; a change
// to another field keeps it, the daily cap off included; taken out, it goes
// back to the default; set to the default, it plans nothing; and removing
// auto_review turns everything off.
func TestApp_autoReviewMaxPerPRLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(auto string) string { return appConfig(env, name, "  auto_review = "+auto) }
	check := func(perPR string, want client.AutoReview) resource.TestCheckFunc {
		want.Events = []string{"opened", "ready_for_review"}
		return resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", perPR),
			func(*terraform.State) error { return env.checkAutoReview(t, name, &want) },
		)
	}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{Config: config(`{}`), Check: check("10", client.AutoReview{MaxPerDay: 50})},
			{Config: config(`{}`), ConfigPlanChecks: noChange},
			{
				Config:           config(`{ max_per_pr = 3 }`),
				ConfigPlanChecks: update,
				Check:            check("3", client.AutoReview{MaxPerDay: 50, MaxPerPR: 3}),
			},
			{Config: config(`{ max_per_pr = 3 }`), ConfigPlanChecks: noChange},
			{
				// A change to another field keeps it.
				Config: config(`{ max_per_pr = 3, max_per_day = 10 }`),
				Check:  check("3", client.AutoReview{MaxPerDay: 10, MaxPerPR: 3}),
			},
			{
				// It holds beside the daily cap off.
				Config: config(`{ max_per_pr = 50, max_per_day = 10, daily_cap = false }`),
				Check:  check("50", client.AutoReview{MaxPerDay: 10, MaxPerPR: 50, DailyCap: new(false)}),
			},
			{
				// Taken out, it goes back to the default.
				Config:           config(`{ max_per_day = 10 }`),
				ConfigPlanChecks: update,
				Check:            check("10", client.AutoReview{MaxPerDay: 10}),
			},
			{
				// Set to the default, it plans nothing.
				Config:           config(`{ max_per_pr = 10, max_per_day = 10 }`),
				ConfigPlanChecks: noChange,
			},
			{
				Config: config(`{ max_per_pr = 1, max_per_day = 10 }`),
				Check:  check("1", client.AutoReview{MaxPerDay: 10, MaxPerPR: 1}),
			},
			{
				Config:           appConfig(env, name, ""),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "auto_review"),
					func(*terraform.State) error { return env.checkAutoReview(t, name, nil) },
				),
			},
		},
	})
}

// max_per_pr is sent only when the configuration sets it, even to the
// default: a create that leaves it out doesn't send it, one that sets it
// does, a change to another field sends it while it is set and never while
// it is left out, and taking it out leaves it out of the change, which puts
// AutoPilot's default back.
func TestApp_autoReviewMaxPerPRSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	lastBody := func() string {
		patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
		return mustJSON(t, requestBody(t, patches[len(patches)-1]))
	}
	created := func(n string) map[string]any {
		for _, post := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
			if body := requestBody(t, post); body["name"] == n {
				auto, _ := body["auto_review"].(map[string]any)
				return auto
			}
		}
		return nil
	}
	const head = `{"auto_review":{"approve_up_to":null,"can_decide":false,"can_decide_own_pr":false,` +
		`"events":["opened","ready_for_review"],`
	expectBody := func(want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if got := lastBody(); got != want {
				return fmt.Errorf("body = %s, want %s", got, want)
			}
			return nil
		}
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, `  auto_review = { max_per_day = 5 }`),
				Check: func(*terraform.State) error {
					if auto := created(name); auto == nil || auto["max_per_pr"] != nil {
						return fmt.Errorf("auto_review = %v, want no max_per_pr", auto)
					}
					return nil
				},
			},
			{
				// Set to the default, it is sent with the next change.
				Config: appConfig(env, name, `  auto_review = { max_per_day = 6, max_per_pr = 10 }`),
				Check:  expectBody(head + `"max_per_day":6,"max_per_pr":10}}`),
			},
			{
				Config: appConfig(env, name, `  auto_review = { max_per_day = 6, max_per_pr = 3 }`),
				Check:  expectBody(head + `"max_per_day":6,"max_per_pr":3}}`),
			},
			{
				Config: appConfig(env, name, `  auto_review = { max_per_day = 7, max_per_pr = 3 }`),
				Check:  expectBody(head + `"max_per_day":7,"max_per_pr":3}}`),
			},
			{
				// Taken out, it is left out of the change.
				Config: appConfig(env, name, `  auto_review = { max_per_day = 7 }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", "10"),
					expectBody(head+`"max_per_day":7}}`),
				),
			},
			{
				Config: appConfig(env, name, `  auto_review = { max_per_day = 8 }`),
				Check:  expectBody(head + `"max_per_day":8}}`),
			},
		},
	})
	// A create that sets it sends it, the default too.
	other := randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, other, `  auto_review = { max_per_pr = 10 }`),
			Check: func(*terraform.State) error {
				if auto := created(other); auto == nil || auto["max_per_pr"] != float64(10) {
					return fmt.Errorf("auto_review = %v, want max_per_pr 10", auto)
				}
				return nil
			},
		}},
	})
}

// The plan refuses a max_per_pr AutoPilot refuses, before anything is sent.
func TestApp_autoReviewMaxPerPRRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	for _, n := range []string{"0", "-1", "51"} {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{{
				Config:      appConfig(env, randName(), "  auto_review = { max_per_pr = "+n+" }"),
				ExpectError: expectErr("auto_review.max_per_pr ... must be between 1 and 50"),
			}},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
}

// max_per_pr changed outside Terraform shows as a change, and the apply puts
// it back as the configuration says: the number set, or the default.
func TestApp_autoReviewMaxPerPRChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		config string
		want   int64
	}{
		{`  auto_review = { max_per_pr = 3 }`, 3},
		{`  auto_review = {}`, 10},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.config)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.AutoReview.MaxPerPR = 7 })
					},
					Config:           config,
					ConfigPlanChecks: update,
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.MaxPerPR != c.want {
							return fmt.Errorf("auto_review = %+v, want max_per_pr %d", v.AutoReview, c.want)
						}
						return nil
					},
				},
				{Config: config, PlanOnly: true},
			},
		})
	}
}

// An imported app's max_per_pr is read into state, so a configuration that
// sets the same plans nothing, and one that leaves it out plans the default.
func TestApp_importWithAutoReviewMaxPerPR(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name:       name,
		AutoReview: &autopilottest.AutoReview{Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, MaxPerPR: 4},
	})
	same := appConfig(env, name, `  auto_review = { max_per_pr = 4 }`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{Config: same, ConfigPlanChecks: noChange},
			{
				Config:           appConfig(env, name, `  auto_review = {}`),
				ConfigPlanChecks: update,
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.MaxPerPR != 10 {
						return fmt.Errorf("auto_review = %+v, want max_per_pr 10", v.AutoReview)
					}
					return nil
				},
			},
		},
	})
}

// An AutoPilot that predates max_per_pr takes auto_review that leaves it
// out, and plans nothing after, since its answer without the field reads as
// the default. One that sets it, even to the default, is refused, since it
// is sent. Rolled back past it, AutoPilot reads as the default: a
// configuration that still sets another number is refused, one that takes
// it out applies other changes and plans nothing, and once AutoPilot is
// rolled forward what it kept shows as a change and the default is put
// back.
func TestApp_autoReviewMaxPerPRWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "auto_review/max_per_pr")

	older.Store(true)
	config := appConfig(env, randName(), `  auto_review = {}`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config, Check: resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", "10")},
			{Config: config, PlanOnly: true},
		},
	})
	for _, n := range []string{"10", "3"} {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{{
				Config:      appConfig(env, randName(), "  auto_review = { max_per_pr = "+n+" }"),
				ExpectError: expectErr("auto_review ... doesn't know this field"),
			}},
		})
	}

	older.Store(false)
	name := randName()
	cfg := func(perPR, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n  auto_review = { %s }", hcl(dev), perPR))
	}
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: cfg("max_per_pr = 3", alice)},
			{
				// Rolled back, a configuration that sets it is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      cfg("max_per_pr = 3", alice),
				ExpectError: expectErr("auto_review ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as the default, so nothing shows as
				// a change.
				Config:           cfg("", alice),
				ConfigPlanChecks: noChange,
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: cfg("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", "10"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: cfg("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is put back to the
				// default.
				PreConfig:        func() { older.Store(false) },
				Config:           cfg("", bob),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", "10"),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.MaxPerPR != 10 {
							return fmt.Errorf("auto_review = %+v, want max_per_pr 10", v.AutoReview)
						}
						return nil
					},
				),
			},
			{Config: cfg("", bob), PlanOnly: true},
		},
	})
}

// A create for a name AutoPilot already holds is told apart by the daily cap
// and max_per_pr too, since AutoPilot compares them with the other fields:
// an app that has either set differs from a configuration that leaves it
// out, and is the same as one that sets it (which is still not taken over,
// as no app is).
func TestApp_autoReviewDailyCapAndMaxPerPRDecideWhetherARecordIsTheSame(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{
		Name: name,
		AutoReview: &autopilottest.AutoReview{
			Events: []string{"opened", "ready_for_review"}, MaxPerDay: 50, DailyCapOff: true, MaxPerPR: 3,
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, `  auto_review = { max_per_pr = 3 }`),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, `  auto_review = { daily_cap = false }`),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, `  auto_review = { daily_cap = false, max_per_pr = 3 }`),
				ExpectError: expectErr("An app with this name already exists ... exactly these values"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 || v.AutoReview == nil || !v.AutoReview.DailyCapOff || v.AutoReview.MaxPerPR != 3 {
		t.Errorf("the existing app was changed: lock_version %d, auto_review %+v", v.LockVersion, v.AutoReview)
	}
}

// A create that turns the daily cap off and sets max_per_pr, and a change
// that takes both out, whose answers are lost are sent again and taken as
// the provider's own: the change, which sends neither, matches an answer
// with the cap on and the default max_per_pr.
func TestApp_autoReviewDailyCapAndMaxPerPRLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, `  auto_review = { daily_cap = false, max_per_pr = 3 }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.daily_cap", "false"),
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", "3"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
						if len(posts) != 2 || posts[0].Status != http.StatusCreated || posts[1].Status != http.StatusOK {
							return fmt.Errorf("want a 201 whose answer was lost, then a 200 for the same create; got %d creates", len(posts))
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, `  auto_review = {}`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "auto_review.daily_cap", "true"),
					resource.TestCheckResourceAttr(appRes, "auto_review.max_per_pr", "10"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK || patches[1].Header.Get("If-Match") != `"1"` {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						if v, _ := env.fake.App(name); v.AutoReview == nil || v.AutoReview.DailyCapOff || v.AutoReview.MaxPerPR != 10 {
							return fmt.Errorf("auto_review = %+v, want the daily cap on and max_per_pr 10", v.AutoReview)
						}
						return nil
					},
				),
			},
		},
	})
}

// olderAutoPilot puts a proxy in front of the test's fake that, while older
// is set, plays an AutoPilot that predates fields or was rolled back past
// them: its answers leave them out, and it refuses a write that sends one as
// a field it doesn't know. What the fake holds is kept, as such an AutoPilot
// keeps a stored value. A field inside an object is named by its path, as
// "auto_review/gate".
func olderAutoPilot(t *testing.T, env *testEnv, fields ...string) (*testEnv, *atomic.Bool) {
	t.Helper()
	var older atomic.Bool
	target, err := url.Parse(env.fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		if !older.Load() || r.Header.Get("Content-Type") != "application/json" {
			return nil
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		var record map[string]any
		if json.Unmarshal(b, &record) == nil {
			for _, f := range fields {
				if parent, child, nested := strings.Cut(f, "/"); nested {
					if obj, ok := record[parent].(map[string]any); ok {
						delete(obj, child)
					}
					continue
				}
				delete(record, f)
			}
			if b, err = json.Marshal(record); err != nil {
				return err
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Set("Content-Length", strconv.Itoa(len(b)))
		return nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if older.Load() && (r.Method == http.MethodPost || r.Method == http.MethodPatch) {
			b, _ := io.ReadAll(r.Body)
			var body map[string]any
			if json.Unmarshal(b, &body) == nil {
				for _, f := range fields {
					held := body
					key := f
					if parent, child, nested := strings.Cut(f, "/"); nested {
						held, _ = body[parent].(map[string]any)
						key = child
					}
					if _, sent := held[key]; sent {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusUnprocessableEntity)
						_, _ = w.Write([]byte(`{"error":"invalid_attribute","code":"invalid_attribute",` +
							`"field":"/` + f + `","message":"AutoPilot doesn't know this field"}`))
						return
					}
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return &testEnv{endpoint: server.URL, token: env.token, fake: env.fake}, &older
}

// An AutoPilot that predates the field takes an app that lists none, left
// out or [], and plans nothing after. Rolled back past it, AutoPilot reads
// as listing none: a configuration that still lists some is refused, one
// that takes them out applies other changes and plans nothing, and once
// AutoPilot is rolled forward the list it kept shows as a change and is
// taken away.
func TestApp_reviewAlsoReadsWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "review_also_reads")
	infra := hcl("example-org/infra")

	older.Store(true)
	for _, also := range []string{"", "\n  review_also_reads = []"} {
		config := appConfig(env, randName(), "  repos = "+infra+also)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{Config: config, PlanOnly: true},
			},
		})
	}

	older.Store(false)
	name := randName()
	config := func(also, dev string) string {
		body := fmt.Sprintf("  repos = %s\n  developers = %s", infra, hcl(dev))
		if also != "" {
			body += "\n  review_also_reads = " + also
		}
		return appConfig(env, name, body)
	}
	modules := hcl("example-org/modules")
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config(modules, alice)},
			{
				// Rolled back, a configuration that lists some is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config(modules, alice),
				ExpectError: expectErr("review_also_reads ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as listing none, so nothing shows
				// as a change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_also_reads.#"),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name)
						if got := mustJSON(t, requestBody(t, patches[len(patches)-1])); got != fmt.Sprintf(`{"developers":[%q]}`, bob) {
							return fmt.Errorf("the change sent %s", got)
						}
						return nil
					},
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, the list AutoPilot kept is taken away.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if v, _ := env.fake.App(name); len(v.ReviewAlsoReads) != 0 {
						return fmt.Errorf("AutoPilot still holds %q", v.ReviewAlsoReads)
					}
					return nil
				},
			},
		},
	})
}

// projectPattern is AutoPilot's own rule for a work tracker project's
// identifier: a capital letter, then capital letters and digits, at most 10
// characters.
func TestProjectPattern(t *testing.T) {
	for _, s := range []string{"A", "Z", "PROJ", "GAMMA2", "Q0", "ABCDEFGHIJ", "A123456789"} {
		if !projectPattern.MatchString(s) {
			t.Errorf("%q refused", s)
		}
	}
	for _, s := range []string{
		"", "proj", "Proj", "pROJ", "1PROJ", "9", "PROJ-1", "PROJ-123", "PROJ_1", "PROJ 1", " PROJ", "PROJ ",
		"PROJ\n", "ABCDEFGHIJK", "ÄPI", "P.J",
	} {
		if projectPattern.MatchString(s) {
			t.Errorf("%q taken", s)
		}
	}
}

// A refusal AutoPilot names either new field in points at its attribute.
func TestAttributeFor_WorkItemProjectsAndMaxReviewsPerDay(t *testing.T) {
	for pointer, want := range map[string]string{
		"/work_item_projects":   "work_item_projects",
		"/work_item_projects/3": "work_item_projects",
		"/max_reviews_per_day":  "max_reviews_per_day",
	} {
		if got := attributeFor(pointer, appAPIFields); got != want {
			t.Errorf("%s: attribute %q, want %q", pointer, got, want)
		}
	}
}

// checkWorkItemProjects checks the work tracker projects AutoPilot holds for
// the app's reviews to read.
func (e *testEnv) checkWorkItemProjects(t *testing.T, name string, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		a, err := e.apiClient(t).GetApp(context.Background(), name)
		if err != nil {
			return err
		}
		// None is [] from AutoPilot and no values here; Equal takes them as one.
		if !slices.Equal(a.WorkItemProjects, want) {
			return fmt.Errorf("AutoPilot holds work_item_projects %q, want %q", a.WorkItemProjects, want)
		}
		return nil
	}
}

// The work tracker projects reviews may read are none unless set; set,
// changed and removed, AutoPilot holds what the configuration says, and the
// plan after each shows nothing. [] is the same as none at AutoPilot.
func TestApp_workItemProjectsLifecycle(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(projects string) string {
		if projects == "" {
			return appConfig(env, name, "")
		}
		return appConfig(env, name, "  work_item_projects = "+projects)
	}
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
	}
	empty := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "work_item_projects.#"),
					env.checkWorkItemProjects(t, name),
				),
			},
			{
				Config:           config(hcl("BETA", "ALPHA")),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "work_item_projects.#", "2"),
					resource.TestCheckTypeSetElemAttr(appRes, "work_item_projects.*", "ALPHA"),
					resource.TestCheckTypeSetElemAttr(appRes, "work_item_projects.*", "BETA"),
					env.checkWorkItemProjects(t, name, "ALPHA", "BETA"),
				),
			},
			{Config: config(hcl("ALPHA", "BETA")), ConfigPlanChecks: empty},
			{
				Config:           config(hcl("GAMMA2")),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "work_item_projects.#", "1"),
					resource.TestCheckTypeSetElemAttr(appRes, "work_item_projects.*", "GAMMA2"),
					env.checkWorkItemProjects(t, name, "GAMMA2"),
				),
			},
			{
				// Removed, they are taken away.
				Config:           config(""),
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "work_item_projects.#"),
					env.checkWorkItemProjects(t, name),
				),
			},
			{Config: config(""), ConfigPlanChecks: empty},
			{
				Config: config("[]"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "work_item_projects.#", "0"),
					env.checkWorkItemProjects(t, name),
				),
			},
		},
	})
}

// The work tracker projects are sent sorted and each once, only when they
// changed and list some, and as [] when some are removed: never when they
// list none, left out or [], so an AutoPilot that predates the field still
// takes the app.
func TestApp_workItemProjectsSent(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name, dev := randName(), randLogin()
	path := "/v1/admin/apps/" + name
	sent := func(want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			patches := env.fake.RequestsMatching(http.MethodPatch, path)
			if len(patches) == 0 {
				return fmt.Errorf("no change was sent")
			}
			if got := mustJSON(t, requestBody(t, patches[len(patches)-1])); got != want {
				return fmt.Errorf("the change sent %s, want %s", got, want)
			}
			return nil
		}
	}
	config := func(projects, devs string) string {
		var body []string
		if projects != "" {
			body = append(body, "  work_item_projects = "+projects)
		}
		if devs != "" {
			body = append(body, "  developers = "+devs)
		}
		return appConfig(env, name, strings.Join(body, "\n"))
	}
	createSent := func(app string, want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
				if body := requestBody(t, r); body["name"] == app {
					got, ok := body["work_item_projects"]
					switch {
					case want == "" && ok:
						return fmt.Errorf("the create sent work_item_projects: %v", body)
					case want != "" && mustJSON(t, got) != want:
						return fmt.Errorf("the create sent work_item_projects %s, want %s", mustJSON(t, got), want)
					}
					return nil
				}
			}
			return fmt.Errorf("no create for %s", app)
		}
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config("", ""), Check: createSent(name, "")},
			{
				Config: config(hcl("BETA", "ALPHA"), ""),
				Check:  sent(`{"work_item_projects":["ALPHA","BETA"]}`),
			},
			{
				// In another order, or one listed twice, it plans nothing.
				Config: config(hcl("ALPHA", "BETA", "ALPHA"), ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Another change doesn't send it.
				Config: config(hcl("ALPHA", "BETA"), hcl(dev)),
				Check:  sent(fmt.Sprintf(`{"developers":[%q]}`, dev)),
			},
			{
				Config: config("", hcl(dev)),
				Check: resource.ComposeAggregateTestCheckFunc(
					sent(`{"work_item_projects":[]}`),
					resource.TestCheckNoResourceAttr(appRes, "work_item_projects.#"),
				),
			},
			{
				// Left out, it is never sent again.
				Config: config("", ""),
				Check:  sent(`{"developers":[]}`),
			},
			{
				// Nor is [], which is none too.
				Config: config("[]", hcl(dev)),
				Check: resource.ComposeAggregateTestCheckFunc(
					sent(fmt.Sprintf(`{"developers":[%q]}`, dev)),
					resource.TestCheckResourceAttr(appRes, "work_item_projects.#", "0"),
				),
			},
		},
	})
	if n := len(env.fake.RequestsMatching(http.MethodPatch, path)); n != 5 {
		t.Errorf("%d changes were sent, want 5", n)
	}

	// A create that lists none doesn't send it; one that lists some does.
	empty, some := randName(), randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, empty, "  work_item_projects = []"),
			Check:  createSent(empty, ""),
		}},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, some, "  work_item_projects = "+hcl("BETA", "ALPHA")),
			Check:  createSent(some, `["ALPHA","BETA"]`),
		}},
	})
}

// The plan refuses what AutoPilot refuses in work_item_projects, before
// anything is sent.
func TestApp_workItemProjectsRefusedAtPlan(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	var many []string
	for i := range 21 {
		many = append(many, fmt.Sprintf("P%d", i))
	}
	const notAProject = "must be a project identifier: a capital letter, then capital letters and digits, at most 10"
	cases := []struct{ projects, err string }{
		{hcl("proj"), notAProject},
		{hcl("Proj"), notAProject},
		{hcl("PROJ-123"), notAProject},
		{hcl("1PROJ"), notAProject},
		{hcl("PROJ_1"), notAProject},
		{hcl("ABCDEFGHIJK"), notAProject},
		{hcl(""), notAProject},
		{hcl("BETA", "beta"), notAProject},
		{hcl(many...), "set must contain at most 20 elements"},
	}
	for _, c := range cases {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{{
				Config:      appConfig(env, randName(), "  work_item_projects = "+c.projects),
				ExpectError: expectErr(c.err),
			}},
		})
	}
	if posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps"); len(posts) != 0 {
		t.Errorf("%d creates were sent", len(posts))
	}
	// Twenty is allowed.
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{Config: appConfig(env, randName(), "  work_item_projects = "+hcl(many[:20]...))}},
	})
}

// Work tracker projects changed outside Terraform show as a change, and the
// apply puts them back as the configuration says: as [] when the
// configuration leaves them out.
func TestApp_workItemProjectsChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		projects string
		outside  []string
		want     []string
	}{
		{"", []string{"BETA"}, []string{}},
		{"  work_item_projects = " + hcl("BETA"), []string{"ALPHA", "BETA"}, []string{"BETA"}},
		{"  work_item_projects = " + hcl("BETA"), []string{}, []string{"BETA"}},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.projects)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.WorkItemProjects = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: func(*terraform.State) error {
						if v, _ := env.fake.App(name); !slices.Equal(v.WorkItemProjects, c.want) {
							return fmt.Errorf("work_item_projects = %q, not put back", v.WorkItemProjects)
						}
						return nil
					},
				},
			},
		})
	}
}

// An imported app's work tracker projects and daily cap are read into
// state, so a configuration that sets the same plans nothing.
func TestApp_importWithWorkItemProjectsAndMaxReviewsPerDay(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, WorkItemProjects: []string{"BETA", "ALPHA"}, MaxReviewsPerDay: 75})
	same := appConfig(env, name, fmt.Sprintf("  work_item_projects  = %s\n  max_reviews_per_day = 75", hcl("ALPHA", "BETA")))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:             same,
				ResourceName:       appRes,
				ImportState:        true,
				ImportStateId:      name,
				ImportStatePersist: true,
			},
			{
				Config: same,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A refusal only AutoPilot can make is reported at work_item_projects.
func TestApp_workItemProjectsRefusedByAutoPilot(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	env.fake.RespondNext(http.MethodPost, "/v1/admin/apps", http.StatusUnprocessableEntity, "application/json",
		`{"error":"invalid_attribute","code":"invalid_attribute","field":"/work_item_projects/0",`+
			`"message":"a project identifier is 1 to 10 capital letters and digits"}`)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config:      appConfig(env, randName(), "  work_item_projects = "+hcl("BETA")),
			ExpectError: expectErr("Error creating AutoPilot app ... work_item_projects ... capital letters and digits"),
		}},
	})
}

// The repositories' daily cap is set, changed and taken away: sent when set,
// and as null when removed, which takes the app back to AutoPilot's default.
func TestApp_maxReviewsPerDay(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, "  max_reviews_per_day = 100"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "max_reviews_per_day", "100"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
							if body := requestBody(t, r); body["name"] == name && body["max_reviews_per_day"] != float64(100) {
								return fmt.Errorf("the create sent %v", body)
							}
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, "  max_reviews_per_day = 100"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: appConfig(env, name, "  max_reviews_per_day = 200"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "max_reviews_per_day", "200"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{"max_reviews_per_day": float64(200)}),
				),
			},
			{
				Config: appConfig(env, name, "  max_reviews_per_day = 1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "max_reviews_per_day", "1"),
					lastAppPatch(t, env, name, map[string]any{"max_reviews_per_day": float64(1)}),
				),
			},
			{
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "max_reviews_per_day"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "4"),
					lastAppPatch(t, env, name, map[string]any{"max_reviews_per_day": nil}),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						if v, _ := env.fake.App(name); v.MaxReviewsPerDay != 0 {
							return fmt.Errorf("AutoPilot still holds %d", v.MaxReviewsPerDay)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A create that leaves the daily cap out doesn't send it, and a change to
// another argument leaves it out, so the app keeps it.
func TestApp_maxReviewsPerDayNotSentWhenUnchanged(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	plain, name := randName(), randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config: appConfig(env, plain, ""),
			Check: func(*terraform.State) error {
				for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
					if body := requestBody(t, r); body["name"] == plain {
						if _, ok := body["max_reviews_per_day"]; ok {
							return fmt.Errorf("the create sent max_reviews_per_day: %v", body)
						}
					}
				}
				return nil
			},
		}},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, "  max_reviews_per_day = 50")},
			{
				Config: appConfig(env, name, "  max_reviews_per_day = 50\n  developers = [\"someone@example.com\"]"),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"developers": []any{"someone@example.com"}}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.MaxReviewsPerDay != 50 {
							return fmt.Errorf("AutoPilot holds %d", v.MaxReviewsPerDay)
						}
						return nil
					},
				),
			},
		},
	})
}

// A daily cap changed outside Terraform shows as a change, and the apply
// puts the configured one back; one set outside Terraform on an app that
// configures none is taken away.
func TestApp_maxReviewsPerDayChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		body    string
		outside int64
		sent    any
		want    int64
	}{
		{"  max_reviews_per_day = 100", 150, float64(100), 100},
		{"  max_reviews_per_day = 100", 0, float64(100), 100},
		{"", 30, nil, 0},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, c.body)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.MaxReviewsPerDay = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: resource.ComposeAggregateTestCheckFunc(
						lastAppPatch(t, env, name, map[string]any{"max_reviews_per_day": c.sent}),
						func(*terraform.State) error {
							if v, _ := env.fake.App(name); v.MaxReviewsPerDay != c.want {
								return fmt.Errorf("AutoPilot holds %d, want %d", v.MaxReviewsPerDay, c.want)
							}
							return nil
						},
					),
				},
			},
		})
	}
}

// The daily cap's range fails the plan.
func TestApp_maxReviewsPerDayPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	var steps []resource.TestStep
	for _, n := range []string{"0", "201", "-1", "1000"} {
		steps = append(steps, resource.TestStep{
			Config:      appConfig(env, name, "  max_reviews_per_day = "+n),
			PlanOnly:    true,
			ExpectError: expectErr("value must be between 1 and 200"),
		})
	}
	runTest(t, resource.TestCase{Steps: steps})
}

// A daily cap that is somehow still unknown at apply is an error, never sent
// as none: that would take the app back to AutoPilot's default.
func TestUnknownMaxReviewsPerDayIsAnError(t *testing.T) {
	var diags diag.Diagnostics
	if got := reviewsPerDayFromModel(appModel{MaxReviewsPerDay: types.Int64Unknown()}, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown max_reviews_per_day gave %v, %v", got, diags)
	}
	diags = nil
	if got := reviewsPerDayFromModel(appModel{MaxReviewsPerDay: types.Int64Null()}, &diags); got == nil || *got != 0 || diags.HasError() {
		t.Errorf("no cap gave %v, %v; it takes the app back to the default", got, diags)
	}
	if got := reviewsPerDayFromModel(appModel{MaxReviewsPerDay: types.Int64Value(120)}, &diags); got == nil || *got != 120 || diags.HasError() {
		t.Errorf("a cap of 120 gave %v, %v", got, diags)
	}
}

// An AutoPilot that predates work_item_projects, max_reviews_per_day and
// approve_as_user takes an app that sets none of them, work_item_projects
// left out or [] and approve_as_user left out or false, and plans nothing
// after. Rolled back past them, AutoPilot reads as setting none: a
// configuration that still sets one is refused, one that takes them out
// applies other changes and plans nothing, and once AutoPilot is rolled
// forward what it kept shows as a change and is taken away.
func TestApp_newAppFieldsWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "work_item_projects", "max_reviews_per_day", "approve_as_user")

	older.Store(true)
	for _, body := range []string{"", "  work_item_projects = []\n  approve_as_user    = false"} {
		config := appConfig(env, randName(), body)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{Config: config, PlanOnly: true},
			},
		})
	}

	older.Store(false)
	name := randName()
	config := func(extra, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n%s", hcl(dev), extra))
	}
	all := "  work_item_projects  = [\"BETA\"]\n  max_reviews_per_day = 100\n  approve_as_user     = true"
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config(all, alice)},
			{
				// Rolled back, a configuration that sets them is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config(all, alice),
				ExpectError: expectErr("doesn't know this field"),
			},
			{
				Config:      config("  max_reviews_per_day = 100", alice),
				ExpectError: expectErr("max_reviews_per_day ... doesn't know this field"),
			},
			{
				Config:      config("  approve_as_user = true", alice),
				ExpectError: expectErr("approve_as_user ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as setting neither, so nothing
				// shows as a change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for them.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "work_item_projects.#"),
					resource.TestCheckNoResourceAttr(appRes, "max_reviews_per_day"),
					resource.TestCheckNoResourceAttr(appRes, "approve_as_user"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is taken away.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{
						"work_item_projects": []any{}, "max_reviews_per_day": nil, "approve_as_user": false,
					}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); len(v.WorkItemProjects) != 0 || v.MaxReviewsPerDay != 0 || v.ApproveAsUser {
							return fmt.Errorf("AutoPilot still holds %q, %d and %v", v.WorkItemProjects, v.MaxReviewsPerDay, v.ApproveAsUser)
						}
						return nil
					},
				),
			},
		},
	})
}

// appPatches counts the changes sent for an app, on the fake.
func appPatches(env *testEnv, name string) int {
	return len(env.fake.RequestsMatching(http.MethodPatch, "/v1/admin/apps/"+name))
}

// Approvals as the code owner user are turned on, off and taken out: sent
// as true to turn them on and as false to turn them off, and never from off
// to off, false and left out alike. The plan after each shows nothing.
func TestApp_approveAsUser(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	empty := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
	}
	holds := func(want bool) resource.TestCheckFunc {
		return func(*terraform.State) error {
			a, err := env.apiClient(t).GetApp(context.Background(), name)
			if err != nil {
				return err
			}
			if a.ApproveAsUser != want {
				return fmt.Errorf("AutoPilot holds approve_as_user %v, want %v", a.ApproveAsUser, want)
			}
			return nil
		}
	}
	// patches checks, on the fake, how many changes were sent so far.
	patches := func(want int) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if env.live() {
				return nil
			}
			if got := appPatches(env, name); got != want {
				return fmt.Errorf("%d changes were sent, want %d", got, want)
			}
			return nil
		}
	}
	on, off := appConfig(env, name, "  approve_as_user = true"), appConfig(env, name, "  approve_as_user = false")
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, ""),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckNoResourceAttr(appRes, "approve_as_user"), holds(false)),
			},
			{
				Config:           on,
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "approve_as_user", "true"),
					lastAppPatch(t, env, name, map[string]any{"approve_as_user": true}),
					holds(true),
				),
			},
			{Config: on, ConfigPlanChecks: empty},
			{
				Config:           off,
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "approve_as_user", "false"),
					lastAppPatch(t, env, name, map[string]any{"approve_as_user": false}),
					patches(2),
					holds(false),
				),
			},
			{Config: off, ConfigPlanChecks: empty},
			{
				// From false to left out is off to off: only the state changes.
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "approve_as_user"),
					patches(2),
					holds(false),
				),
			},
			{Config: on, Check: resource.ComposeAggregateTestCheckFunc(patches(3), holds(true))},
			{
				// Taken out, it is sent as false.
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "approve_as_user"),
					lastAppPatch(t, env, name, map[string]any{"approve_as_user": false}),
					patches(4),
					holds(false),
				),
			},
			{Config: appConfig(env, name, ""), ConfigPlanChecks: empty},
		},
	})
}

// A create sends approve_as_user only when it is true, and a change to
// another argument leaves it out.
func TestApp_approveAsUserSentOnlyWhenOn(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	off, on := randName(), randName()
	created := func(app string) map[string]any {
		for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
			if body := requestBody(t, r); body["name"] == app {
				return body
			}
		}
		return nil
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, off, "  approve_as_user = false"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "approve_as_user", "false"),
					func(*terraform.State) error {
						if body := created(off); body == nil || body["approve_as_user"] != nil {
							return fmt.Errorf("the create sent %v", body)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, off, "  approve_as_user = false"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, on, "  approve_as_user = true"),
				Check: func(*terraform.State) error {
					if body := created(on); body == nil || body["approve_as_user"] != true {
						return fmt.Errorf("the create sent %v", body)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, on, "  approve_as_user = true\n  developers = [\"someone@example.com\"]"),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, on, map[string]any{"developers": []any{"someone@example.com"}}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(on); !v.ApproveAsUser {
							return fmt.Errorf("AutoPilot turned it off")
						}
						return nil
					},
				),
			},
		},
	})
}

// approve_as_user changed outside Terraform shows as a change, and the apply
// puts it back as the configuration says: off, left out or false, is sent as
// false.
func TestApp_approveAsUserChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	for _, c := range []struct {
		body    string
		outside bool
	}{
		{"  approve_as_user = true", false},
		{"  approve_as_user = false", true},
		{"", true},
	} {
		name := randName()
		config := appConfig(env, name, c.body)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.ApproveAsUser = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: resource.ComposeAggregateTestCheckFunc(
						lastAppPatch(t, env, name, map[string]any{"approve_as_user": !c.outside}),
						func(*terraform.State) error {
							if v, _ := env.fake.App(name); v.ApproveAsUser == c.outside {
								return fmt.Errorf("approve_as_user = %v, not put back", v.ApproveAsUser)
							}
							return nil
						},
					),
				},
			},
		})
	}
}

// An imported app's approve_as_user is read into state, so a configuration
// that sets the same plans nothing.
func TestApp_importWithApproveAsUser(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, ApproveAsUser: true})
	config := appConfig(env, name, "  approve_as_user = true")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config, ResourceName: appRes, ImportState: true, ImportStateId: name, ImportStatePersist: true},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// approve_as_user takes only true or false.
func TestApp_approveAsUserPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config:      appConfig(env, randName(), `  approve_as_user = "sometimes"`),
			PlanOnly:    true,
			ExpectError: expectErr("Inappropriate value for attribute \"approve_as_user\""),
		}},
	})
}

// approve_as_user somehow still unknown at apply is an error, never sent as
// off; null is off.
func TestUnknownApproveAsUserIsAnError(t *testing.T) {
	var diags diag.Diagnostics
	if got := approveAsUserFromModel(appModel{ApproveAsUser: types.BoolUnknown()}, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown approve_as_user gave %v, %v", got, diags)
	}
	diags = nil
	if got := approveAsUserFromModel(appModel{ApproveAsUser: types.BoolNull()}, &diags); got == nil || *got || diags.HasError() {
		t.Errorf("null approve_as_user gave %v, %v; it is off", got, diags)
	}
}

// Proposals of review rules are turned on, off and taken out: sent as true
// to turn them on and as false to turn them off, and never from off to off,
// false and left out alike. The plan after each shows nothing.
func TestApp_proposeReviewRules(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	empty := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
	}
	holds := func(want bool) resource.TestCheckFunc {
		return func(*terraform.State) error {
			a, err := env.apiClient(t).GetApp(context.Background(), name)
			if err != nil {
				return err
			}
			if a.ProposeReviewRules != want {
				return fmt.Errorf("AutoPilot holds propose_review_rules %v, want %v", a.ProposeReviewRules, want)
			}
			return nil
		}
	}
	// patches checks, on the fake, how many changes were sent so far.
	patches := func(want int) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if env.live() {
				return nil
			}
			if got := appPatches(env, name); got != want {
				return fmt.Errorf("%d changes were sent, want %d", got, want)
			}
			return nil
		}
	}
	on, off := appConfig(env, name, "  propose_review_rules = true"), appConfig(env, name, "  propose_review_rules = false")
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, name, ""),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckNoResourceAttr(appRes, "propose_review_rules"), holds(false)),
			},
			{
				Config:           on,
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "propose_review_rules", "true"),
					lastAppPatch(t, env, name, map[string]any{"propose_review_rules": true}),
					holds(true),
				),
			},
			{Config: on, ConfigPlanChecks: empty},
			{
				Config:           off,
				ConfigPlanChecks: update,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "propose_review_rules", "false"),
					lastAppPatch(t, env, name, map[string]any{"propose_review_rules": false}),
					patches(2),
					holds(false),
				),
			},
			{Config: off, ConfigPlanChecks: empty},
			{
				// From false to left out is off to off: only the state changes.
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "propose_review_rules"),
					patches(2),
					holds(false),
				),
			},
			{Config: on, Check: resource.ComposeAggregateTestCheckFunc(patches(3), holds(true))},
			{
				// Taken out, it is sent as false.
				Config: appConfig(env, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "propose_review_rules"),
					lastAppPatch(t, env, name, map[string]any{"propose_review_rules": false}),
					patches(4),
					holds(false),
				),
			},
			{Config: appConfig(env, name, ""), ConfigPlanChecks: empty},
		},
	})
}

// propose_review_rules and approve_as_user are two flags: turning one on or
// off sends only that one, and leaves the other as it is.
func TestApp_proposeReviewRulesApartFromApproveAsUser(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	config := func(asUser, rules bool) string {
		return appConfig(env, name, fmt.Sprintf("  approve_as_user      = %t\n  propose_review_rules = %t", asUser, rules))
	}
	holds := func(asUser, rules bool) resource.TestCheckFunc {
		return func(*terraform.State) error {
			if v, _ := env.fake.App(name); v.ApproveAsUser != asUser || v.ProposeReviewRules != rules {
				return fmt.Errorf("AutoPilot holds approve_as_user %v and propose_review_rules %v, want %v and %v",
					v.ApproveAsUser, v.ProposeReviewRules, asUser, rules)
			}
			return nil
		}
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config(true, false), Check: holds(true, false)},
			{
				Config: config(true, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"propose_review_rules": true}),
					holds(true, true),
				),
			},
			{
				Config: config(false, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"approve_as_user": false}),
					holds(false, true),
				),
			},
			{
				Config: config(true, false),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"approve_as_user": true, "propose_review_rules": false}),
					holds(true, false),
				),
			},
			{
				Config: config(true, false),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A create sends propose_review_rules only when it is true, and a change to
// another argument leaves it out, so the app keeps it.
func TestApp_proposeReviewRulesSentOnlyWhenOn(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	off, on := randName(), randName()
	created := func(app string) map[string]any {
		for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
			if body := requestBody(t, r); body["name"] == app {
				return body
			}
		}
		return nil
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, off, "  propose_review_rules = false"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "propose_review_rules", "false"),
					func(*terraform.State) error {
						if body := created(off); body == nil || body["propose_review_rules"] != nil {
							return fmt.Errorf("the create sent %v", body)
						}
						return nil
					},
				),
			},
			{
				Config: appConfig(env, off, "  propose_review_rules = false"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config: appConfig(env, on, "  propose_review_rules = true"),
				Check: func(*terraform.State) error {
					if body := created(on); body == nil || body["propose_review_rules"] != true {
						return fmt.Errorf("the create sent %v", body)
					}
					return nil
				},
			},
			{
				Config: appConfig(env, on, "  propose_review_rules = true\n  developers = [\"someone@example.com\"]"),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, on, map[string]any{"developers": []any{"someone@example.com"}}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(on); !v.ProposeReviewRules {
							return fmt.Errorf("AutoPilot turned it off")
						}
						return nil
					},
				),
			},
		},
	})
}

// propose_review_rules changed outside Terraform shows as a change, and the
// apply puts it back as the configuration says: off, left out or false, is
// sent as false.
func TestApp_proposeReviewRulesChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	for _, c := range []struct {
		body    string
		outside bool
	}{
		{"  propose_review_rules = true", false},
		{"  propose_review_rules = false", true},
		{"", true},
	} {
		name := randName()
		config := appConfig(env, name, c.body)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) { v.ProposeReviewRules = c.outside })
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: resource.ComposeAggregateTestCheckFunc(
						lastAppPatch(t, env, name, map[string]any{"propose_review_rules": !c.outside}),
						func(*terraform.State) error {
							if v, _ := env.fake.App(name); v.ProposeReviewRules == c.outside {
								return fmt.Errorf("propose_review_rules = %v, not put back", v.ProposeReviewRules)
							}
							return nil
						},
					),
				},
			},
		})
	}
}

// An imported app's propose_review_rules is read into state, so a
// configuration that sets the same plans nothing.
func TestApp_importWithProposeReviewRules(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, ProposeReviewRules: true})
	config := appConfig(env, name, "  propose_review_rules = true")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config, ResourceName: appRes, ImportState: true, ImportStateId: name, ImportStatePersist: true},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	// An import can't tell false from left out, so a configuration that says
	// false plans one update after it, which only records the false: it
	// sends nothing, and the plan after is empty.
	off := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: off})
	offConfig := appConfig(env, off, "  propose_review_rules = false")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: offConfig, ResourceName: appRes, ImportState: true, ImportStateId: off, ImportStatePersist: true},
			{
				Config: offConfig,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "propose_review_rules", "false"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						if n := appPatches(env, off); n != 0 {
							return fmt.Errorf("%d changes were sent, want none", n)
						}
						return nil
					},
				),
			},
			{
				Config: offConfig,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A create for a name AutoPilot already holds is told apart by
// propose_review_rules too, since AutoPilot compares it with the other
// fields: an app that has it on differs from a configuration that leaves it
// out, and is the same as one that turns it on (which is still not taken
// over, as no app is).
func TestApp_proposeReviewRulesDecidesWhetherARecordIsTheSame(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, ProposeReviewRules: true})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, ""),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, "  propose_review_rules = true"),
				ExpectError: expectErr("An app with this name already exists ... exactly these values"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 || !v.ProposeReviewRules {
		t.Errorf("the existing app was changed: lock_version %d, propose_review_rules %v", v.LockVersion, v.ProposeReviewRules)
	}
}

// A create and a change whose answers are lost are sent again, with
// propose_review_rules: AutoPilot answers the repeat of the create with the
// app it made, and the repeat one version behind of the change with 200, so
// neither is taken for someone else's.
func TestApp_proposeReviewRulesLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, "  propose_review_rules = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "propose_review_rules", "true"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
						if len(posts) != 2 || posts[0].Status != http.StatusCreated || posts[1].Status != http.StatusOK {
							return fmt.Errorf("want a 201 whose answer was lost, then a 200 for the same create; got %d creates", len(posts))
						}
						for _, p := range posts {
							if requestBody(t, p)["propose_review_rules"] != true {
								return fmt.Errorf("a create left out propose_review_rules")
							}
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, "  propose_review_rules = false"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "propose_review_rules", "false"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{"propose_review_rules": false}),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK || patches[1].Header.Get("If-Match") != `"1"` {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						if v, _ := env.fake.App(name); v.ProposeReviewRules {
							return fmt.Errorf("AutoPilot still holds propose_review_rules")
						}
						return nil
					},
				),
			},
		},
	})
}

// propose_review_rules takes only true or false.
func TestApp_proposeReviewRulesPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			Config:      appConfig(env, randName(), `  propose_review_rules = "sometimes"`),
			PlanOnly:    true,
			ExpectError: expectErr("Inappropriate value for attribute \"propose_review_rules\""),
		}},
	})
}

// propose_review_rules somehow still unknown at apply is an error, never
// sent as off; null is off.
func TestUnknownProposeReviewRulesIsAnError(t *testing.T) {
	var diags diag.Diagnostics
	if got := proposeReviewRulesFromModel(appModel{ProposeReviewRules: types.BoolUnknown()}, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown propose_review_rules gave %v, %v", got, diags)
	}
	diags = nil
	if got := proposeReviewRulesFromModel(appModel{ProposeReviewRules: types.BoolNull()}, &diags); got == nil || *got || diags.HasError() {
		t.Errorf("null propose_review_rules gave %v, %v; it is off", got, diags)
	}
	if got := proposeReviewRulesFromModel(appModel{ProposeReviewRules: types.BoolValue(true)}, &diags); got == nil || !*got || diags.HasError() {
		t.Errorf("true propose_review_rules gave %v, %v", got, diags)
	}
}

// An AutoPilot that predates propose_review_rules takes an app that leaves
// it out or sets it to false, and plans nothing after. Rolled back past it,
// AutoPilot reads as the app having it off: a configuration that still
// turns it on is refused, one that takes it out applies other changes and
// plans nothing, and once AutoPilot is rolled forward what it kept shows as
// a change and is taken away.
func TestApp_proposeReviewRulesWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "propose_review_rules")

	older.Store(true)
	for _, body := range []string{"", "  propose_review_rules = false"} {
		config := appConfig(env, randName(), body)
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{Config: config, PlanOnly: true},
			},
		})
	}
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{{
			// A create that turns it on is refused before anything is made.
			Config:      appConfig(env, randName(), "  propose_review_rules = true"),
			ExpectError: expectErr("propose_review_rules ... doesn't know this field"),
		}},
	})

	older.Store(false)
	name := randName()
	config := func(extra, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n%s", hcl(dev), extra))
	}
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config("  propose_review_rules = true", alice)},
			{
				// Rolled back, a configuration that turns it on is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config("  propose_review_rules = true", alice),
				ExpectError: expectErr("propose_review_rules ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as having it off, so nothing shows
				// as a change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for it.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "propose_review_rules"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is taken away.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "propose_review_rules"),
					lastAppPatch(t, env, name, map[string]any{"propose_review_rules": false}),
					func(*terraform.State) error {
						if v, _ := env.fake.App(name); v.ProposeReviewRules {
							return fmt.Errorf("AutoPilot still holds propose_review_rules")
						}
						return nil
					},
				),
			},
			{Config: config("", bob), PlanOnly: true},
		},
	})
}

// A refusal AutoPilot names either of the app's flags in points at its
// attribute.
func TestAttributeFor_AppFlags(t *testing.T) {
	for pointer, want := range map[string]string{
		"/approve_as_user":      "approve_as_user",
		"/propose_review_rules": "propose_review_rules",
	} {
		if got := attributeFor(pointer, appAPIFields); got != want {
			t.Errorf("%s: attribute %q, want %q", pointer, got, want)
		}
	}
}

// reviewModelHCL is the reviews' model and effort as configuration, each
// left out when "".
func reviewModelHCL(model, effort string) string {
	var b strings.Builder
	if model != "" {
		fmt.Fprintf(&b, "  review_model  = %q\n", model)
	}
	if effort != "" {
		fmt.Fprintf(&b, "  review_effort = %q\n", effort)
	}
	return b.String()
}

// checkReviewModel checks the model and effort the fake holds for an app.
func (env *testEnv) checkReviewModel(name, model, effort string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if env.live() {
			return nil
		}
		if v, _ := env.fake.App(name); v.ReviewModel != model || v.ReviewEffort != effort {
			return fmt.Errorf("AutoPilot holds %q at %q, want %q at %q", v.ReviewModel, v.ReviewEffort, model, effort)
		}
		return nil
	}
}

// The reviews' model and effort are set, changed and taken away. They are
// one choice, so a change to either sends both: review_model always, null
// for the default, and review_effort when set. Removing both sends
// review_model null alone. The plan after each shows nothing.
func TestApp_reviewModel(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	config := func(model, effort string) string { return appConfig(env, name, reviewModelHCL(model, effort)) }
	runTest(t, resource.TestCase{
		CheckDestroy: checkAppsGone(t, env),
		Steps: []resource.TestStep{
			{
				Config: config("opus", "high"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_model", "opus"),
					resource.TestCheckResourceAttr(appRes, "review_effort", "high"),
					env.checkReviewModel(name, "opus", "high"),
					func(*terraform.State) error {
						if env.live() {
							return nil
						}
						for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
							if body := requestBody(t, r); body["name"] == name &&
								(body["review_model"] != "opus" || body["review_effort"] != "high") {
								return fmt.Errorf("the create sent %v", body)
							}
						}
						return nil
					},
				),
			},
			{
				Config: config("opus", "high"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// A change to the effort alone sends both.
				Config: config("opus", "xhigh"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_effort", "xhigh"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{"review_model": "opus", "review_effort": "xhigh"}),
				),
			},
			{
				// The effort taken out goes back to the model's default.
				Config: config("opus", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_model", "opus"),
					resource.TestCheckNoResourceAttr(appRes, "review_effort"),
					lastAppPatch(t, env, name, map[string]any{"review_model": "opus"}),
					env.checkReviewModel(name, "opus", ""),
				),
			},
			{
				// An effort without a model is the default model at that
				// effort, sent with review_model null.
				Config: config("", "low"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_model"),
					resource.TestCheckResourceAttr(appRes, "review_effort", "low"),
					lastAppPatch(t, env, name, map[string]any{"review_model": nil, "review_effort": "low"}),
					env.checkReviewModel(name, "", "low"),
				),
			},
			{
				Config: config("", "low"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: config("sonnet", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_model", "sonnet"),
					resource.TestCheckNoResourceAttr(appRes, "review_effort"),
					lastAppPatch(t, env, name, map[string]any{"review_model": "sonnet"}),
				),
			},
			{
				// Both taken out go back to the defaults.
				Config: config("", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_model"),
					resource.TestCheckNoResourceAttr(appRes, "review_effort"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "6"),
					lastAppPatch(t, env, name, map[string]any{"review_model": nil}),
					env.checkReviewModel(name, "", ""),
				),
			},
			{
				Config: config("", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A create that leaves both out sends neither, one that sets only the
// effort sends it with review_model null, and a change to another argument
// leaves them out, so the app keeps them.
func TestApp_reviewModelNotSentWhenUnchanged(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	plain, effortOnly, name := randName(), randName(), randName()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, plain, "")},
			{
				Config: appConfig(env, effortOnly, `  review_effort = "medium"`),
				Check: func(*terraform.State) error {
					for _, r := range env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps") {
						body := requestBody(t, r)
						_, model := body["review_model"]
						_, effort := body["review_effort"]
						switch body["name"] {
						case plain:
							if model || effort {
								return fmt.Errorf("the create sent the reviews' model: %v", body)
							}
						case effortOnly:
							if !model || body["review_model"] != nil || body["review_effort"] != "medium" {
								return fmt.Errorf("the create sent %v", body)
							}
						}
					}
					return nil
				},
			},
		},
	})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: appConfig(env, name, reviewModelHCL("opus", "max"))},
			{
				Config: appConfig(env, name, reviewModelHCL("opus", "max")+`  developers = ["someone@example.com"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"developers": []any{"someone@example.com"}}),
					env.checkReviewModel(name, "opus", "max"),
				),
			},
		},
	})
}

// A model or effort changed outside Terraform shows as a change, and the
// apply puts the configured pair back, both sent; one set outside Terraform
// on an app that configures none is taken away.
func TestApp_reviewModelChangedOutsideTerraformIsPutBack(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	cases := []struct {
		model, effort               string
		outsideModel, outsideEffort string
		sent                        map[string]any
	}{
		{"opus", "high", "sonnet", "", map[string]any{"review_model": "opus", "review_effort": "high"}},
		{"opus", "high", "opus", "low", map[string]any{"review_model": "opus", "review_effort": "high"}},
		{"", "medium", "opus", "medium", map[string]any{"review_model": nil, "review_effort": "medium"}},
		{"", "", "opus", "max", map[string]any{"review_model": nil}},
	}
	for _, c := range cases {
		name := randName()
		config := appConfig(env, name, reviewModelHCL(c.model, c.effort))
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{
				{Config: config},
				{
					PreConfig: func() {
						env.fake.ChangeAppOutOfBand(name, func(v *autopilottest.AppView) {
							v.ReviewModel, v.ReviewEffort = c.outsideModel, c.outsideEffort
						})
					},
					Config: config,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
					},
					Check: resource.ComposeAggregateTestCheckFunc(
						lastAppPatch(t, env, name, c.sent),
						env.checkReviewModel(name, c.model, c.effort),
					),
				},
				{Config: config, PlanOnly: true},
			},
		})
	}
}

// An imported app's model and effort are read into state, so a
// configuration that sets the same plans nothing.
func TestApp_importWithReviewModel(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, ReviewModel: "opus", ReviewEffort: "high"})
	config := appConfig(env, name, reviewModelHCL("opus", "high"))
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config, ResourceName: appRes, ImportState: true, ImportStateId: name, ImportStatePersist: true},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// A create for a name AutoPilot already holds is told apart by the model
// and effort too, since AutoPilot compares them with the other fields.
func TestApp_reviewModelDecidesWhetherARecordIsTheSame(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	env.fake.SeedApp(autopilottest.AppView{Name: name, ReviewModel: "opus", ReviewEffort: "high"})
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				Config:      appConfig(env, name, ""),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, reviewModelHCL("opus", "")),
				ExpectError: expectErr("An app with this name already exists ... values that differ from this configuration"),
			},
			{
				Config:      appConfig(env, name, reviewModelHCL("opus", "high")),
				ExpectError: expectErr("An app with this name already exists ... exactly these values"),
			},
		},
	})
	if v, _ := env.fake.App(name); v.LockVersion != 1 || v.ReviewModel != "opus" || v.ReviewEffort != "high" {
		t.Errorf("the existing app was changed: lock_version %d, %q at %q", v.LockVersion, v.ReviewModel, v.ReviewEffort)
	}
}

// A create and a change whose answers are lost are sent again, with the
// model and effort: AutoPilot answers the repeat of the create with the app
// it made, and the repeat one version behind of the change with 200, so
// neither is taken for someone else's.
func TestApp_reviewModelLostAnswers(t *testing.T) {
	env := newTestEnv(t)
	env.requireFake(t)
	name := randName()
	path := "/v1/admin/apps/" + name
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPost, "/v1/admin/apps") },
				Config:    appConfig(env, name, reviewModelHCL("opus", "high")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(appRes, "review_model", "opus"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "1"),
					func(*terraform.State) error {
						posts := env.fake.RequestsMatching(http.MethodPost, "/v1/admin/apps")
						if len(posts) != 2 || posts[0].Status != http.StatusCreated || posts[1].Status != http.StatusOK {
							return fmt.Errorf("want a 201 whose answer was lost, then a 200 for the same create; got %d creates", len(posts))
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { env.fake.DropNextResponse(http.MethodPatch, path) },
				Config:    appConfig(env, name, reviewModelHCL("", "high")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_model"),
					resource.TestCheckResourceAttr(appRes, "lock_version", "2"),
					lastAppPatch(t, env, name, map[string]any{"review_model": nil, "review_effort": "high"}),
					func(*terraform.State) error {
						patches := env.fake.RequestsMatching(http.MethodPatch, path)
						if len(patches) != 2 || patches[1].Status != http.StatusOK || patches[1].Header.Get("If-Match") != `"1"` {
							return fmt.Errorf("want a change whose answer was lost, then the same change answered 200; got %d changes", len(patches))
						}
						return nil
					},
					env.checkReviewModel(name, "", "high"),
				),
			},
		},
	})
}

// A model or effort AutoPilot would refuse fails the plan: a versioned
// name, Haiku, and a family spelled in another case among them.
func TestApp_reviewModelPlanTimeValidation(t *testing.T) {
	env := newTestEnv(t)
	name := randName()
	var steps []resource.TestStep
	for _, body := range []string{
		reviewModelHCL("sonnet-5-5", ""),
		reviewModelHCL("opus-5-5", ""),
		reviewModelHCL("haiku-4-5", ""),
		reviewModelHCL("haiku", ""),
		reviewModelHCL("Opus", ""),
		reviewModelHCL("sonnet-4-5", "high"),
		reviewModelHCL("opus", "extreme"),
		reviewModelHCL("", "HIGH"),
		reviewModelHCL("", "none"),
	} {
		steps = append(steps, resource.TestStep{
			Config:      appConfig(env, name, body),
			PlanOnly:    true,
			ExpectError: expectErr("value must be one of"),
		})
	}
	runTest(t, resource.TestCase{Steps: steps})
}

// A model or effort somehow still unknown at apply is an error, never sent
// as the default; none of either takes the app's choice away.
func TestUnknownReviewModelIsAnError(t *testing.T) {
	var diags diag.Diagnostics
	m := appModel{ReviewModel: types.StringUnknown(), ReviewEffort: types.StringNull()}
	if got := reviewModelFromModel(m, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown review_model gave %v, %v", got, diags)
	}
	diags = nil
	m = appModel{ReviewModel: types.StringValue("opus"), ReviewEffort: types.StringUnknown()}
	if got := reviewModelFromModel(m, &diags); got != nil || !diags.HasError() {
		t.Errorf("unknown review_effort gave %v, %v", got, diags)
	}
	diags = nil
	m = appModel{ReviewModel: types.StringNull(), ReviewEffort: types.StringValue("high")}
	if got := reviewModelFromModel(m, &diags); got == nil || *got != (client.ReviewModel{Effort: "high"}) || diags.HasError() {
		t.Errorf("an effort alone gave %v, %v", got, diags)
	}
	m = appModel{ReviewModel: types.StringNull(), ReviewEffort: types.StringNull()}
	if got := reviewModelFromModel(m, &diags); got == nil || *got != (client.ReviewModel{}) || diags.HasError() {
		t.Errorf("no choice gave %v, %v; it takes the app's choice away", got, diags)
	}
}

// An AutoPilot that predates review_model and review_effort takes an app
// that leaves both out, and plans nothing after. Rolled back past them,
// AutoPilot reads as the app choosing none: a configuration that still sets
// either is refused, one that takes them out applies other changes and
// plans nothing, and once AutoPilot is rolled forward what it kept shows as
// a change and is taken away.
func TestApp_reviewModelWithAnOlderAutoPilot(t *testing.T) {
	base := newTestEnv(t)
	base.requireFake(t)
	env, older := olderAutoPilot(t, base, "review_model", "review_effort")

	older.Store(true)
	plain := appConfig(env, randName(), "")
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: plain},
			{Config: plain, PlanOnly: true},
		},
	})
	for _, body := range []string{reviewModelHCL("opus", ""), reviewModelHCL("", "high")} {
		runTest(t, resource.TestCase{
			Steps: []resource.TestStep{{
				// A create that sets either is refused before anything is
				// made; an effort alone goes with review_model null.
				Config:      appConfig(env, randName(), body),
				ExpectError: expectErr("review_model ... doesn't know this field"),
			}},
		})
	}

	older.Store(false)
	name := randName()
	config := func(extra, dev string) string {
		return appConfig(env, name, fmt.Sprintf("  developers = %s\n%s", hcl(dev), extra))
	}
	both := reviewModelHCL("opus", "high")
	alice, bob := randLogin(), randLogin()
	runTest(t, resource.TestCase{
		Steps: []resource.TestStep{
			{Config: config(both, alice)},
			{
				// Rolled back, a configuration that sets them is refused.
				PreConfig:   func() { older.Store(true) },
				Config:      config(both, alice),
				ExpectError: expectErr("review_model ... doesn't know this field"),
			},
			{
				// Taken out, the app reads as choosing none, so nothing shows
				// as a change.
				Config: config("", alice),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Other changes apply, and nothing is sent for them.
				Config: config("", bob),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(appRes, "review_model"),
					resource.TestCheckNoResourceAttr(appRes, "review_effort"),
					lastAppPatch(t, env, name, map[string]any{"developers": []any{bob}}),
					env.checkReviewModel(name, "opus", "high"),
				),
			},
			{Config: config("", bob), PlanOnly: true},
			{
				// Rolled forward, what AutoPilot kept is taken away.
				PreConfig: func() { older.Store(false) },
				Config:    config("", bob),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(appRes, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					lastAppPatch(t, env, name, map[string]any{"review_model": nil}),
					env.checkReviewModel(name, "", ""),
				),
			},
			{Config: config("", bob), PlanOnly: true},
		},
	})
}

// A refusal AutoPilot names either field in points at its attribute.
func TestAttributeFor_ReviewModel(t *testing.T) {
	for pointer, want := range map[string]string{
		"/review_model":  "review_model",
		"/review_effort": "review_effort",
	} {
		if got := attributeFor(pointer, appAPIFields); got != want {
			t.Errorf("%s: attribute %q, want %q", pointer, got, want)
		}
	}
}
