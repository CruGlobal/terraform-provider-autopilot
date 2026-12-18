package client

import (
	"cmp"
	"context"
	"slices"
)

// App is a unit of consent: the repositories it owns, the senders it accepts
// work from (with the kinds it accepts from each), the people who may start
// work for it themselves, and their GitHub logins. It also holds the app's
// credential policy, the worker its tasks run in, its automatic reviews, the
// other repositories and the work tracker projects its reviews also read,
// its repositories' daily cap on the reviews people ask for from GitHub,
// whether its reviews' approvals may go as a code owner user, whether
// AutoPilot may propose rules for its repositories' REVIEW.md, and the model
// and effort its reviews run on.
type App struct {
	Name       string   `json:"name"`
	Repos      []string `json:"repos"`
	Accepts    []Accept `json:"accepts"`
	Developers []string `json:"developers"`
	// GitHubLogins pairs GitHub logins with the developers they belong to,
	// for reviews started from GitHub. Nil when the AutoPilot predates the
	// field.
	GitHubLogins []GitHubLogin `json:"github_logins"`
	// Credential is "bedrock" or "seat_first", or nil when the app has no
	// credential policy of its own (or the AutoPilot predates the field).
	Credential *string `json:"credential"`
	// WhenSeatsFull is "wait" or "fall_back" with seat_first, and nil
	// otherwise.
	WhenSeatsFull *string `json:"when_seats_full"`
	// WorkerImage is "node", "ruby", "ruby-browser", "python" or "go", or nil
	// for node (or when the AutoPilot predates the field).
	WorkerImage *string `json:"worker_image"`
	// WorkerCPU and WorkerMemory are the size of the app's workers, in CPU
	// units and MiB, both or neither. Nil is the worker's own size.
	WorkerCPU    *int64 `json:"worker_cpu"`
	WorkerMemory *int64 `json:"worker_memory"`
	// AutoReview is the app's automatic reviews, or nil when it has none (or
	// the AutoPilot predates the field).
	AutoReview *AutoReview `json:"auto_review"`
	// ReviewAlsoReads are other repositories, as owner/name, that the reviews
	// of the app's own repositories also read, read-only. Empty (or nil, when
	// the AutoPilot predates the field) is none.
	ReviewAlsoReads []string `json:"review_also_reads"`
	// WorkItemProjects are the work tracker projects, by identifier, whose
	// work items the reviews of the app's repositories may read when a pull
	// request names one. Empty (or nil, when the AutoPilot predates the
	// field) is none.
	WorkItemProjects []string `json:"work_item_projects"`
	// MaxReviewsPerDay is the most reviews people ask for from GitHub on each
	// of the app's repositories in 24 hours, from 1 to 200, or nil for
	// AutoPilot's default (or when the AutoPilot predates the field).
	MaxReviewsPerDay *int64 `json:"max_reviews_per_day"`
	// ApproveAsUser lets the app's reviews approve, on a repository where
	// AutoPilot otherwise only comments, by an approval AutoPilot's service
	// posts as a separate code owner user. False when the AutoPilot predates
	// the field.
	ApproveAsUser bool `json:"approve_as_user"`
	// ProposeReviewRules lets AutoPilot open draft pull requests that add a
	// rule to the REVIEW.md of the app's repositories, from how people
	// answered its review findings. False when the AutoPilot predates the
	// field.
	ProposeReviewRules bool `json:"propose_review_rules"`
	// ReviewModel is the model family of AutoPilot's own reviews of the
	// app's repositories, "sonnet" or "opus", or nil for AutoPilot's
	// default, Sonnet (or when the AutoPilot predates the field).
	ReviewModel *string `json:"review_model"`
	// ReviewEffort is that model's effort, "low", "medium", "high", "xhigh"
	// or "max", or nil for the default: xhigh when ReviewModel is nil too,
	// otherwise Claude Code's own default for the model (or when the
	// AutoPilot predates the field).
	ReviewEffort *string `json:"review_effort"`
	LockVersion  int64   `json:"lock_version"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
}

// AutoEvents are the pull_request actions an app's automatic reviews may
// start on, in the order AutoPilot keeps them.
var AutoEvents = []string{"opened", "ready_for_review", "synchronize"}

// AutoReview is an app's automatic reviews: AutoPilot reviews the pull
// requests into the default branch of the app's repositories on its own,
// with no label, as the app's own service identity, and a GitHub Actions
// workflow it lists may ask for one. AutoPilot takes it as one setting: a
// write sends every field (the workflows and the bots only when there are
// some, the gate only when it is on, own_prs only when it isn't wait, the
// daily cap only when it is off, and the cap on each pull request only when
// the configuration sets it), and a field it leaves out is AutoPilot's
// default, not what was kept.
type AutoReview struct {
	// Events are the actions that start one: some of AutoEvents. Empty only
	// with Workflows.
	Events []string `json:"events"`
	// Workflows are the GitHub Actions workflows that may ask for one with
	// their OIDC token, each as GitHub names the workflow a job ran
	// (job_workflow_ref) on a branch:
	// owner/repo/.github/workflows/<file>.yml@refs/heads/<branch>. Empty (or
	// nil, when the AutoPilot predates the field) is none.
	Workflows []string `json:"workflows"`
	// MaxPerDay is the most automatic reviews of the app's repositories in 24
	// hours, from 1 to 200. It holds them back only while DailyCap is on.
	MaxPerDay int64 `json:"max_per_day"`
	// DailyCap is whether MaxPerDay holds them back. Off, MaxPerDay is kept
	// but not enforced; MaxPerPR still holds. Nil (when the AutoPilot
	// predates the field) is on, its default; read it with DailyCapOn.
	DailyCap *bool `json:"daily_cap"`
	// MaxPerPR is the most automatic reviews of any one pull request in 24
	// hours, from 1 to 50, whatever DailyCap says. Zero is AutoPilot's
	// default, DefaultMaxPerPR: a write leaves it out, and an AutoPilot that
	// predates the field answers without it. Read it with MaxPerPROrDefault.
	MaxPerPR int64 `json:"max_per_pr"`
	// CanDecide lets them approve or request changes.
	CanDecide bool `json:"can_decide"`
	// CanDecideOwnPR lets them decide, with CanDecide, on a pull request that
	// may be one of the app's developers' own.
	CanDecideOwnPR bool `json:"can_decide_own_pr"`
	// ApproveUpTo is, with CanDecide, the most risk a pull request may carry
	// for them to approve it: low, medium or high. Empty means no ceiling,
	// which is also what AutoPilot's null reads as.
	ApproveUpTo string `json:"approve_up_to"`
	// Gate, with CanDecide, gives each head they take a check run of its own,
	// "AutoPilot review gate", that a ruleset can require: it passes where
	// the review approves, fails where it asks for changes, and otherwise
	// waits for a person with write access to approve that head. False when
	// the AutoPilot predates the field.
	Gate bool `json:"gate"`
	// OwnPRs is, with Gate, how the gate's check treats AutoPilot's own pull
	// requests: OwnPRsWait, OwnPRsPass or OwnPRsReview. Empty when the
	// AutoPilot predates the field, which is the same as OwnPRsWait.
	OwnPRs string `json:"own_prs"`
	// Bots are the bots whose pull requests they take, as a person's, each
	// by its exact login as GitHub names a pull request's author: an App's
	// slug and [bot], such as renovate[bot]. Empty (or nil, when the
	// AutoPilot predates the field) is none.
	Bots []string `json:"bots"`
}

// How the gate's check treats AutoPilot's own pull requests: OwnPRsWait, the
// default, waits for a person with write access to approve, as for any
// bot's; OwnPRsPass passes them with no review, as Dependabot's; and
// OwnPRsReview has the automatic review review them, and the check goes by
// that review.
const (
	OwnPRsWait   = "wait"
	OwnPRsPass   = "pass"
	OwnPRsReview = "review"
)

// OwnPRsValues are the values of own_prs, in this order.
var OwnPRsValues = []string{OwnPRsWait, OwnPRsPass, OwnPRsReview}

// OwnPRsOrWait is how the gate treats AutoPilot's own pull requests, with
// none (an AutoPilot that predates the field) read as OwnPRsWait.
func (a AutoReview) OwnPRsOrWait() string {
	if a.OwnPRs == "" {
		return OwnPRsWait
	}
	return a.OwnPRs
}

// DefaultMaxPerPR is AutoPilot's cap on the automatic reviews of any one
// pull request in 24 hours, for an app that doesn't set max_per_pr.
const DefaultMaxPerPR int64 = 10

// MaxPerPROrDefault is the cap on the automatic reviews of any one pull
// request, with none (left out, or an AutoPilot that predates the field)
// read as DefaultMaxPerPR.
func (a AutoReview) MaxPerPROrDefault() int64 {
	if a.MaxPerPR == 0 {
		return DefaultMaxPerPR
	}
	return a.MaxPerPR
}

// DailyCapOn reports whether max_per_day holds the automatic reviews back,
// with none (an AutoPilot that predates the field) read as on.
func (a AutoReview) DailyCapOn() bool { return a.DailyCap == nil || *a.DailyCap }

// AutoReviewSetting is a write of an app's automatic reviews: On to turn
// them on or change them, or a nil On to take them away (sent as null).
type AutoReviewSetting struct {
	On *AutoReview
}

func (a *App) recordName() string {
	if a == nil {
		return ""
	}
	return a.Name
}

func (a *App) version() int64 {
	if a == nil {
		return 0
	}
	return a.LockVersion
}

// Accept is one sender an app accepts work from.
type Accept struct {
	Sender string   `json:"sender"`
	Kinds  []string `json:"kinds"`
	// CanDecide lets that sender's review-pr tasks approve or request changes
	// on the app's repositories.
	CanDecide bool `json:"can_decide"`
	// CanAutoMerge lets GitHub's auto-merge be turned on for the pull
	// requests that sender's implement-work-item and fix-error tasks open on
	// the app's repositories, when the task asks for it.
	CanAutoMerge bool `json:"can_auto_merge"`
	// CanDecideOwnPR lets a deciding review that a built-in sender makes for
	// a person decide on a pull request that may be that person's own, too.
	// False when the AutoPilot predates the field.
	CanDecideOwnPR bool `json:"can_decide_own_pr"`
	// ApproveUpTo is, with CanDecide, the most risk a pull request may carry
	// for that sender's reviews to approve it: low, medium or high. Empty
	// means no ceiling, which is also what AutoPilot's null reads as, and
	// what an AutoPilot that predates the field gives.
	ApproveUpTo string `json:"approve_up_to"`
}

// GitHubLogin is one developer's GitHub login. A review started from GitHub
// by that login runs in the developer's name.
type GitHubLogin struct {
	// Login is a GitHub login, in lowercase.
	Login string `json:"login"`
	// Developer is one of the app's developers: their sign-in login, an
	// email address in lowercase.
	Developer string `json:"developer"`
}

// CredentialPolicy is an app's credential policy. AutoPilot takes it as one:
// a write that sends credential sets when_seats_full too, so a
// when_seats_full left out is null.
type CredentialPolicy struct {
	// Credential is "bedrock" or "seat_first", or "" to take the app's own
	// policy away (sent as null).
	Credential string
	// WhenSeatsFull is "wait" or "fall_back" with seat_first, and ""
	// otherwise (not sent).
	WhenSeatsFull string
}

// WorkerSize is the size of an app's workers. AutoPilot takes it as one: a
// write that sends either field sets both, so one left out is null.
type WorkerSize struct {
	// CPU is in CPU units, 1024 to a vCPU, or 0 to take the size away (sent
	// as null, with Memory).
	CPU int64
	// Memory is in MiB, or 0 with CPU 0.
	Memory int64
}

// ReviewModel is the model and effort of AutoPilot's own reviews of an app's
// repositories. AutoPilot takes it as one, as it does the credential policy:
// a write that sends review_model sets review_effort too, so an effort left
// out is null, and review_effort sent alone is refused. Unlike
// when_seats_full, an effort goes with any model, the default included.
type ReviewModel struct {
	// Model is the family "sonnet" or "opus", or "" for AutoPilot's default
	// (sent as null).
	Model string
	// Effort is "low", "medium", "high", "xhigh" or "max", or "" for the
	// default (not sent): xhigh with no Model, otherwise Claude Code's own
	// default for the model.
	Effort string
}

// AppSpec is what a create or a change sends. A nil list is not sent at all;
// an empty, non-nil list is sent as []. A nil Policy, WorkerImage, Size,
// MaxReviewsPerDay, ApproveAsUser, ProposeReviewRules or ReviewModel is not
// sent either.
type AppSpec struct {
	Repos        []string
	Accepts      []Accept
	Developers   []string
	GitHubLogins []GitHubLogin
	Policy       *CredentialPolicy
	// WorkerImage is "node", "ruby", "ruby-browser", "python" or "go", or ""
	// to take the app back to node (sent as null).
	WorkerImage *string
	Size        *WorkerSize
	// AutoReview is the app's automatic reviews, sent whole; nil is not sent.
	AutoReview *AutoReviewSetting
	// ReviewAlsoReads are the other repositories the app's reviews also read,
	// sent sorted and each once. Like every list, nil is not sent (so an
	// AutoPilot that predates the field still takes the app), and an empty,
	// non-nil list is sent as [], which takes them all away.
	ReviewAlsoReads []string
	// WorkItemProjects are the work tracker projects whose items the app's
	// reviews may read, sent sorted and each once. Like every list, nil is
	// not sent (so an AutoPilot that predates the field still takes the
	// app), and an empty, non-nil list is sent as [], which takes them all
	// away.
	WorkItemProjects []string
	// MaxReviewsPerDay is the app's repositories' daily cap on the reviews
	// people ask for from GitHub, or 0 to take the app back to AutoPilot's
	// default (sent as null). Nil is not sent, so an AutoPilot that predates
	// the field still takes the app.
	MaxReviewsPerDay *int64
	// ApproveAsUser is sent as it is: true to turn approvals as the code
	// owner user on, false to turn them off. Nil is not sent, so an
	// AutoPilot that predates the field still takes the app.
	ApproveAsUser *bool
	// ProposeReviewRules is sent as it is: true to let AutoPilot propose
	// rules for the REVIEW.md of the app's repositories, false to stop it.
	// Nil is not sent, so an AutoPilot that predates the field still takes
	// the app.
	ProposeReviewRules *bool
	// ReviewModel is the model and effort of the app's reviews, sent as one:
	// review_model always (null for the default) and review_effort when set.
	// Nil is not sent, so an AutoPilot that predates the fields still takes
	// the app.
	ReviewModel *ReviewModel
}

func (s AppSpec) fields() Fields {
	f := Fields{}
	if s.Repos != nil {
		f["repos"] = sortedUnique(s.Repos)
	}
	if s.Accepts != nil {
		f["accepts"] = acceptsBody(s.Accepts)
	}
	if s.Developers != nil {
		f["developers"] = sortedUnique(s.Developers)
	}
	if s.GitHubLogins != nil {
		f["github_logins"] = normalizeGitHubLogins(s.GitHubLogins)
	}
	if s.Policy != nil {
		if s.Policy.Credential == "" {
			f["credential"] = nil
		} else {
			f["credential"] = s.Policy.Credential
		}
		if s.Policy.WhenSeatsFull != "" {
			f["when_seats_full"] = s.Policy.WhenSeatsFull
		}
	}
	if s.WorkerImage != nil {
		if *s.WorkerImage == "" {
			f["worker_image"] = nil
		} else {
			f["worker_image"] = *s.WorkerImage
		}
	}
	if s.Size != nil {
		if s.Size.CPU == 0 {
			f["worker_cpu"], f["worker_memory"] = nil, nil
		} else {
			f["worker_cpu"], f["worker_memory"] = s.Size.CPU, s.Size.Memory
		}
	}
	if s.AutoReview != nil {
		if s.AutoReview.On == nil {
			f["auto_review"] = nil
		} else {
			f["auto_review"] = autoReviewBody(*s.AutoReview.On)
		}
	}
	if s.ReviewAlsoReads != nil {
		f["review_also_reads"] = sortedUnique(s.ReviewAlsoReads)
	}
	if s.WorkItemProjects != nil {
		f["work_item_projects"] = sortedUnique(s.WorkItemProjects)
	}
	if s.MaxReviewsPerDay != nil {
		if *s.MaxReviewsPerDay == 0 {
			f["max_reviews_per_day"] = nil
		} else {
			f["max_reviews_per_day"] = *s.MaxReviewsPerDay
		}
	}
	if s.ApproveAsUser != nil {
		f["approve_as_user"] = *s.ApproveAsUser
	}
	if s.ProposeReviewRules != nil {
		f["propose_review_rules"] = *s.ProposeReviewRules
	}
	if s.ReviewModel != nil {
		f["review_model"] = nullableString(s.ReviewModel.Model)
		if s.ReviewModel.Effort != "" {
			f["review_effort"] = s.ReviewModel.Effort
		}
	}
	return f
}

// autoReviewBody is automatic reviews as a write sends them: every field,
// the events in AutoPilot's order, each once, and no ceiling as null. Unlike
// an accepts entry's flags, the knobs are sent even when off: every
// AutoPilot that takes auto_review knows those five fields, and the body
// then says exactly what the plan does, not what AutoPilot's defaults would.
// The workflows, the bots, the gate, own_prs, the daily cap and the cap on
// each pull request are the exceptions: the workflows and the bots sent
// sorted and each once, and only when there are some, never as [] or null;
// the gate only when it is on, never as false; own_prs only when it is pass
// or review, never as wait; the daily cap only when it is off, never as
// true; and the cap on each pull request only when it is set (not zero).
// AutoPilot's default for each is none, off, wait, on or its own number,
// which a write that leaves it out gets, and an AutoPilot that predates one
// refuses the field, so an app that lists no workflow and no bot, has no
// gate, leaves own_prs at wait, keeps the daily cap and leaves the cap on
// each pull request out still works with it.
func autoReviewBody(a AutoReview) map[string]any {
	body := map[string]any{
		"events":            normalizeEvents(a.Events),
		"max_per_day":       a.MaxPerDay,
		"can_decide":        a.CanDecide,
		"can_decide_own_pr": a.CanDecideOwnPR,
		"approve_up_to":     nullableString(a.ApproveUpTo),
	}
	if workflows := sortedUnique(a.Workflows); len(workflows) > 0 {
		body["workflows"] = workflows
	}
	if a.Gate {
		body["gate"] = true
	}
	if own := a.OwnPRsOrWait(); own != OwnPRsWait {
		body["own_prs"] = own
	}
	if !a.DailyCapOn() {
		body["daily_cap"] = false
	}
	if a.MaxPerPR != 0 {
		body["max_per_pr"] = a.MaxPerPR
	}
	if bots := sortedUnique(a.Bots); len(bots) > 0 {
		body["bots"] = bots
	}
	return body
}

// nullableString is "" as null, and any other string as itself.
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// normalizeEvents is events as AutoPilot keeps them: each once, in
// AutoEvents' order. An event AutoPilot doesn't know goes last, for it to
// refuse; the plan refuses it first.
func normalizeEvents(events []string) []string {
	out := []string{}
	for _, e := range AutoEvents {
		if slices.Contains(events, e) {
			out = append(out, e)
		}
	}
	for _, e := range sortedUnique(events) {
		if !slices.Contains(AutoEvents, e) {
			out = append(out, e)
		}
	}
	return out
}

// sameAutoReview reports whether two settings of automatic reviews are the
// same, nil being none. No workflows or bots, nil or empty, is the same
// either way, and so is own_prs wait, the daily cap on and the default cap
// on each pull request, sent or answered, or left out.
func sameAutoReview(x, y *AutoReview) bool {
	if x == nil || y == nil {
		return x == y
	}
	return slices.Equal(normalizeEvents(x.Events), normalizeEvents(y.Events)) &&
		slices.Equal(sortedUnique(x.Workflows), sortedUnique(y.Workflows)) && x.MaxPerDay == y.MaxPerDay &&
		x.CanDecide == y.CanDecide && x.CanDecideOwnPR == y.CanDecideOwnPR && x.ApproveUpTo == y.ApproveUpTo &&
		x.Gate == y.Gate && x.OwnPRsOrWait() == y.OwnPRsOrWait() && x.DailyCapOn() == y.DailyCapOn() &&
		x.MaxPerPROrDefault() == y.MaxPerPROrDefault() && slices.Equal(sortedUnique(x.Bots), sortedUnique(y.Bots))
}

// Empty reports whether the spec would send nothing.
func (s AppSpec) Empty() bool { return len(s.fields()) == 0 }

// acceptsBody is accepts as the API keeps them: sorted by sender, each with
// its kinds sorted. can_decide, can_auto_merge and can_decide_own_pr are sent
// only when true, so an entry that doesn't allow one never carries it, and an
// AutoPilot that predates can_auto_merge or can_decide_own_pr still takes an
// entry without it; false is the API's default for all three. approve_up_to
// is sent only when set, for the same reason: no ceiling is the API's
// default.
func acceptsBody(accepts []Accept) []map[string]any {
	sorted := normalizeAccepts(accepts)
	out := make([]map[string]any, 0, len(sorted))
	for _, a := range sorted {
		entry := map[string]any{"sender": a.Sender, "kinds": a.Kinds}
		if a.CanDecide {
			entry["can_decide"] = true
		}
		if a.CanAutoMerge {
			entry["can_auto_merge"] = true
		}
		if a.CanDecideOwnPR {
			entry["can_decide_own_pr"] = true
		}
		if a.ApproveUpTo != "" {
			entry["approve_up_to"] = a.ApproveUpTo
		}
		out = append(out, entry)
	}
	return out
}

func normalizeAccepts(accepts []Accept) []Accept {
	out := make([]Accept, 0, len(accepts))
	for _, a := range accepts {
		kinds := sortedUnique(a.Kinds)
		if kinds == nil {
			kinds = []string{}
		}
		out = append(out, Accept{
			Sender: a.Sender, Kinds: kinds,
			CanDecide: a.CanDecide, CanAutoMerge: a.CanAutoMerge, CanDecideOwnPR: a.CanDecideOwnPR,
			ApproveUpTo: a.ApproveUpTo,
		})
	}
	slices.SortFunc(out, func(x, y Accept) int { return cmp.Compare(x.Sender, y.Sender) })
	return out
}

// normalizeGitHubLogins is GitHub logins as the API keeps them: sorted by
// login, an entry listed twice exactly kept once. nil stays nil (not sent);
// an empty list stays an empty, non-nil list (sent as []). Two entries for
// one login with different developers are both kept, for AutoPilot to
// refuse; the plan refuses them first.
func normalizeGitHubLogins(logins []GitHubLogin) []GitHubLogin {
	if logins == nil {
		return nil
	}
	out := slices.Clone(logins)
	slices.SortFunc(out, func(x, y GitHubLogin) int {
		return cmp.Or(cmp.Compare(x.Login, y.Login), cmp.Compare(x.Developer, y.Developer))
	})
	return slices.Compact(out)
}

// reflectedIn reports whether an app holds everything the spec sends.
func (s AppSpec) reflectedIn(app *App) bool {
	if s.Repos != nil && !slices.Equal(sortedUnique(s.Repos), sortedUnique(app.Repos)) {
		return false
	}
	if s.Developers != nil && !slices.Equal(sortedUnique(s.Developers), sortedUnique(app.Developers)) {
		return false
	}
	if s.GitHubLogins != nil && !slices.Equal(normalizeGitHubLogins(s.GitHubLogins), normalizeGitHubLogins(app.GitHubLogins)) {
		return false
	}
	if s.Accepts != nil && !slices.EqualFunc(normalizeAccepts(s.Accepts), normalizeAccepts(app.Accepts),
		func(x, y Accept) bool {
			return x.Sender == y.Sender && x.CanDecide == y.CanDecide && x.CanAutoMerge == y.CanAutoMerge &&
				x.CanDecideOwnPR == y.CanDecideOwnPR && x.ApproveUpTo == y.ApproveUpTo && slices.Equal(x.Kinds, y.Kinds)
		}) {
		return false
	}
	if s.Policy != nil && (deref(app.Credential) != s.Policy.Credential || deref(app.WhenSeatsFull) != s.Policy.WhenSeatsFull) {
		return false
	}
	if s.WorkerImage != nil && deref(app.WorkerImage) != *s.WorkerImage {
		return false
	}
	if s.Size != nil && (derefInt(app.WorkerCPU) != s.Size.CPU || derefInt(app.WorkerMemory) != s.Size.Memory) {
		return false
	}
	if s.AutoReview != nil && !sameAutoReview(s.AutoReview.On, app.AutoReview) {
		return false
	}
	if s.ReviewAlsoReads != nil && !slices.Equal(sortedUnique(s.ReviewAlsoReads), sortedUnique(app.ReviewAlsoReads)) {
		return false
	}
	if s.WorkItemProjects != nil && !slices.Equal(sortedUnique(s.WorkItemProjects), sortedUnique(app.WorkItemProjects)) {
		return false
	}
	if s.MaxReviewsPerDay != nil && derefInt(app.MaxReviewsPerDay) != *s.MaxReviewsPerDay {
		return false
	}
	if s.ApproveAsUser != nil && app.ApproveAsUser != *s.ApproveAsUser {
		return false
	}
	if s.ProposeReviewRules != nil && app.ProposeReviewRules != *s.ProposeReviewRules {
		return false
	}
	if s.ReviewModel != nil && (deref(app.ReviewModel) != s.ReviewModel.Model || deref(app.ReviewEffort) != s.ReviewModel.Effort) {
		return false
	}
	return true
}

// deref is a nullable string's value, or "" for null.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// derefInt is a nullable number's value, or 0 for null.
func derefInt(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

const appsPath = "/apps"

// ListApps lists the apps, by name.
func (c *Client) ListApps(ctx context.Context) ([]App, error) {
	return listRecords[App](ctx, c, appsPath)
}

// GetApp reads an app. An app that doesn't exist answers 404.
func (c *Client) GetApp(ctx context.Context, name string) (*App, error) {
	return getRecord[*App](ctx, c, recordPath(appsPath, name))
}

// CreateApp creates an app. Only the fields spec sets are sent; the others
// take the API's defaults (all empty).
func (c *Client) CreateApp(ctx context.Context, name string, spec AppSpec) (*App, CreateOutcome, error) {
	fields := spec.fields()
	fields["name"] = name
	return createRecord[*App](ctx, c, appsPath, name, fields)
}

// UpdateApp changes the fields spec sends; the others stay as they are.
func (c *Client) UpdateApp(ctx context.Context, name string, spec AppSpec, lockVersion int64) (*App, error) {
	return patchRecord(ctx, c, recordPath(appsPath, name), spec.fields(), lockVersion, spec.reflectedIn)
}

// DeleteApp removes an app at once. An app that is already gone is success.
func (c *Client) DeleteApp(ctx context.Context, name string, lockVersion int64) error {
	return deleteRecord(ctx, c, recordPath(appsPath, name), lockVersion)
}
