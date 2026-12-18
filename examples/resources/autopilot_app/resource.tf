locals {
  developers = ["first.developer@example.com", "second.developer@example.com"]
}

resource "autopilot_app" "billing" {
  name = "billing"

  # The repositories this app owns. A repository belongs to one app at most.
  repos = ["example-org/billing-api", "example-org/billing-web"]

  # The senders it accepts work from, and the kinds it accepts from each.
  accepts = [
    {
      sender = "tracker"
      kinds  = ["implement-work-item", "fix-error", "review-pr"]
      # Let the tracker's review-pr tasks approve or request changes.
      can_decide = true
      # Let GitHub's auto-merge be turned on for the pull requests the
      # tracker's tasks open, when a task asks for it. GitHub merges each one
      # once the repository allows auto-merge and its required checks and
      # reviews pass.
      can_auto_merge = true
    },
    {
      sender = "monitor"
      kinds  = ["fix-error"]
    },
    {
      # Pull request reviews the developers start from GitHub.
      sender = "autopilot-github"
      kinds  = ["review-pr"]
      # Let them approve or request changes. On a pull request that may be
      # the asker's own they still only comment, unless can_decide_own_pr
      # is set to true as well. That check goes by the pull request's author
      # alone, so read can_decide's caveats before turning this on.
      can_decide = true
      # Approve only pull requests rated low risk. An approval of one rated
      # medium or high, or one it couldn't rate, is posted as a comment
      # instead, saying why. Requests for changes aren't limited.
      approve_up_to = "low"
    },
  ]

  # The people who may start work for this app themselves.
  developers = local.developers

  # Each developer's GitHub login, so a review they start from GitHub runs
  # in their name. Every developer here must be in developers too.
  github_logins = [
    { login = "example-first-dev", developer = "first.developer@example.com" },
    { login = "example-second-dev", developer = "second.developer@example.com" },
  ]

  # What its tasks' model calls run on: a Claude seat when one has room,
  # and Bedrock when every seat is full.
  credential      = "seat_first"
  when_seats_full = "fall_back"

  # The worker its tasks run in: the ruby image, on a bigger task than the
  # default of 2 vCPU and 8 GB.
  worker_image  = "ruby"
  worker_cpu    = 4096
  worker_memory = 16384

  # Review each pull request into the default branch when it is opened or
  # marked ready, with no label, as the app's own service identity. Drafts
  # wait until they are ready, and forks' pull requests are skipped, as are
  # bots' unless bots lists them.
  auto_review = {
    events      = ["opened", "ready_for_review"]
    max_per_day = 50
    # Let them approve pull requests rated low risk. A developer's own pull
    # request still only gets a comment, unless can_decide_own_pr is set to
    # true as well. With it off, they decide only once every developer's
    # GitHub login is in github_logins: until then, any pull request may be
    # a developer's own.
    can_decide    = true
    approve_up_to = "low"
  }

  # Let the reviews of this app's repositories read the work item a pull
  # request names, such as EXAMPLE-123 in its title or branch, from these
  # projects of the work tracker AutoPilot reads, and check the change
  # against what the item asks. Anyone who can push a branch to these
  # repositories and have it reviewed can have any item of these projects
  # read, so list only projects they may read.
  work_item_projects = ["EXAMPLE"]

  # Take up to 50 reviews a day that people ask for from GitHub, with the
  # label or the command, on each of this app's repositories, instead of
  # AutoPilot's default of 20. Automatic reviews don't count against it.
  max_reviews_per_day = 50

  # Let AutoPilot learn from how people answer its review findings. Once a
  # week, where people keep dismissing, or keep acting on, one kind of
  # finding in one top folder, it opens a draft pull request that adds one
  # rule to the repository's REVIEW.md, for a person to merge or close. It
  # does nothing unless AutoPilot's own settings list the repository too.
  propose_review_rules = true
}

resource "autopilot_app" "infrastructure" {
  name  = "infrastructure"
  repos = ["example-org/infrastructure"]

  # Review a pull request only when a GitHub Actions workflow asks, such as
  # once the repository's CI passes. The workflow's job has
  # `id-token: write` and asks AutoPilot with the OIDC token GitHub gives
  # it, so no secret is stored. AutoPilot's own documentation has a
  # workflow to copy. Only this file on the main branch may ask: a pull
  # request's own copy of it can't.
  auto_review = {
    # Required with workflows. [] means nothing is reviewed on its own.
    events    = []
    workflows = ["example-org/infrastructure/.github/workflows/autopilot-review.yml@refs/heads/main"]
  }

  # Let the reviews of this app's repositories also read the modules its
  # Terraform roots use, read-only, at the ref each module source pins.
  # Each must have the same owner as one of repos. Anyone who can push a
  # branch to example-org/infrastructure and have it reviewed, and anyone
  # who can read its reviews, can see what these repositories hold.
  review_also_reads = ["example-org/terraform-modules"]

  # Where AutoPilot otherwise only comments on this repository, let a review
  # that may approve (can_decide) post its approval as a separate GitHub user
  # that is a code owner, whose token AutoPilot's service holds. AutoPilot's
  # GitHub App then never approves or requests changes here itself. It does
  # nothing unless the service has that user's token.
  approve_as_user = true

  # Run this app's reviews on Opus at high effort, since a missed finding in
  # infrastructure costs more than the review. AutoPilot runs the current
  # Opus version, so a new model version needs no change here. Sonnet is the
  # default. Opus uses up the Claude seats' limits faster and costs more per
  # token on Bedrock, and a higher effort costs more on either model, so
  # choose them only where the reviews need it.
  review_model  = "opus"
  review_effort = "high"
}

resource "autopilot_app" "payments" {
  name  = "payments"
  repos = ["example-org/payments-api"]

  # Give each pull request head the automatic review takes a check that
  # decides, "AutoPilot review gate", from AutoPilot's GitHub App, for the
  # repository's ruleset to require. It passes where the review approves,
  # fails where the review asks for changes, and otherwise waits until
  # someone with write access approves the pull request at that commit.
  # Require "AutoPilot review gate", never the review's own check,
  # "AutoPilot review (automatic)", which always ends neutral. The gate
  # needs can_decide and every event, so each push gets its own review and
  # its own check. It fails closed: where the ruleset requires the check, a
  # head without one can't merge. So turn the gate on only once AutoPilot
  # runs a release that has it, then require the check; and take the check
  # out of the ruleset before turning the gate off, or later pull requests
  # can't merge.
  auto_review = {
    events     = ["opened", "ready_for_review", "synchronize"]
    can_decide = true
    # A pull request rated above low risk waits for a person.
    approve_up_to = "low"
    gate          = true
    # Pass the pull requests AutoPilot opens itself with no review, as
    # Dependabot's are. A commit someone with write access pushes onto one
    # of them passes unreviewed too. "review" has the automatic review
    # review them instead, and "wait", the default, waits for a writer's
    # approval. Needs an AutoPilot release that knows own_prs.
    own_prs = "pass"
    # Review Renovate's pull requests as a person's, so their check goes by
    # that review instead of waiting for a writer. Listing a bot trusts
    # whoever can make it open a pull request: its code, such as a package
    # version it picked, runs in the review's install and checks, without
    # the Sidekiq Pro key or the repositories in review_also_reads. Listing
    # github-actions[bot] would trust every writer's workflow, and listing
    # Dependabot has its pull requests reviewed instead of passing the gate
    # with none. Never list an AutoPilot GitHub App, this environment's or
    # another's. Needs an AutoPilot release that knows bots.
    bots = ["renovate[bot]"]
    # Don't hold these reviews to max_per_day. With every push reviewed, a
    # busy day could pass the cap, and each head past it would wait for a
    # writer. The Claude seats' usage limits still apply, and max_per_pr
    # still bounds a pull request that is pushed to over and over.
    daily_cap = false
    # Review any one pull request at most 15 times in 24 hours, a few more
    # than AutoPilot's default of 10, since every push gets its own review.
    # daily_cap = false and max_per_pr need an AutoPilot release that knows
    # them.
    max_per_pr = 15
  }
}
