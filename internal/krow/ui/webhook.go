package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"krow/internal/krow/apply"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The forge webhooks: an event launches a definition krow already holds.
//
// These are the only routes a machine outside the cluster may reach, and the shape of them is the
// interesting part, because the obvious design fails the gate the whole product is built on.
//
// **krow is not the queue.** A delivery either creates a Job now or is refused; nothing is recorded
// as pending, nothing is retried, no attempt is counted. If krow is down when the push happens, the
// workflow run waits in the forge — where the queue already is — and the forge's own redelivery is
// the retry. A `pending_delivery` table would be state on the critical path of a launch, which is
// the tripwire in docs/DESIGN.md.
//
// **The definition is named in the URL, not in the payload.** `/hooks/<engine>/{definition}` is what
// you paste into the forge's settings, so the mapping from a repository to what runs lives in the
// forge's configuration rather than in a table here. It also means a payload cannot choose what to
// execute: the URL is signed configuration, the body is data.
//
// **A redelivery must not run twice**, and no memory is kept to ensure that. The Job name embeds a
// run id derived from the delivery id, the Job is created rather than applied, and the duplicate is
// refused by the apiserver.
//
// **Three forges, one core.** Everything below the decode is shared, deliberately: the fork check,
// the zero-commit check and the full-SHA check are the three refusals standing between an outside
// contributor and a machine SSH key, and three copies of them would be three chances to drift. Only
// the payload shapes and the header names differ, and those live in the per-engine decoders.
//
// Availability is stated rather than hidden: this is the on-demand regime, exactly like the Run
// button. A definition with a schedule keeps firing without krow; a definition triggered by a hook
// does not.

// hookDelivery is what any forge's delivery reduces to. Everything else in a payload is ignored on
// purpose: a receiver that reads more of an untrusted body has more to get wrong, and none of the
// rest influences what runs — the URL decides that.
type hookDelivery struct {
	// ID makes the launch idempotent, and a delivery without one is refused.
	ID string
	// Event is normalised into the vocabulary model.TriggerSpec accepts, so one ref pattern and one
	// event name mean the same thing on all three forges.
	Event string
	// Ref is what the trigger's ref patterns are matched against, in the `refs/heads/…` spelling.
	Ref string
	// Commit is the commit the event was about, read only when the trigger follows the ref. Taken
	// from the signed payload rather than resolved against the forge: resolving afterwards would
	// race a second push and build something the event never referred to.
	Commit string
	// Repository is the full name of the repository the hook is configured on, for the log.
	Repository string
	// Fork is true when Commit lives somewhere other than Repository. The distinction the ref
	// filter cannot make: a pull request from a fork carries a head branch name — `main`, very
	// often — while the commit behind it is in a stranger's copy.
	Fork bool
	// ForkName is the head repository, for the refusal message.
	ForkName string
	// Deleted is a branch or tag deletion: a ref the filter may well admit, with no commit to build.
	Deleted bool
	// Ping is the forge checking its own configuration. Answered without launching.
	Ping bool
	// Action is the payload's `action`, which is how one thing happening is told from the two or
	// three deliveries it produces: `opened` / `synchronize` / `closed` for a pull request.
	Action string
}

// zeroCommit is what a push payload holds when a branch was deleted — git's null object id.
//
// Without this check a branch deletion would launch a pipeline against a commit that does not
// exist, and the failure would be a clone error inside a pod rather than a refusal naming the cause.
const zeroCommit = "0000000000000000000000000000000000000000"

func (s *Server) githubHook(w http.ResponseWriter, r *http.Request) {
	s.forgeHook(w, r, model.ForgeGitHub)
}

func (s *Server) gitlabHook(w http.ResponseWriter, r *http.Request) {
	s.forgeHook(w, r, model.ForgeGitLab)
}

func (s *Server) bitbucketHook(w http.ResponseWriter, r *http.Request) {
	s.forgeHook(w, r, model.ForgeBitbucket)
}

// forgeHook launches the named definition.
//
// The signature has already been verified by Guard, which is why there is no check for it here and
// why there must never be one added: two places to verify is one place to get out of step.
func (s *Server) forgeHook(w http.ResponseWriter, r *http.Request, engine model.ForgeEngine) {
	name := r.PathValue("definition")
	label := engine.Label()

	del, err := decodeDelivery(engine, r)
	if err != nil {
		// Refused, not tolerated. The body is authenticated, so a payload that will not parse means
		// the sender and this receiver disagree about the format — which is worth a red delivery.
		s.Logger.Warn("refused an unparseable webhook body",
			"forge", label, "definition", name, "err", err)
		http.Error(w, "The payload could not be read. Nothing was launched.", http.StatusBadRequest)
		return
	}

	// A forge sends a ping when the hook is created, and a hook whose first delivery fails shows up
	// red in its settings for ever. Answered without launching, so "did I paste the URL and the
	// secret correctly" has an answer that does not involve running a job to find out.
	//
	// The message is careful about what it claims: the ping answers for the secret and says nothing
	// about the name, because a green ping for a URL that fires into nothing is worse than a red
	// one — nobody looks again.
	if del.Ping {
		s.Logger.Info("forge hook ping", "forge", label, "definition", name, "delivery", del.ID)
		writeHookOK(w, "krow received the ping and the secret verified. Whether "+name+
			" exists is not checked here — the first real delivery answers that, and says so "+
			"plainly if it does not.")
		return
	}

	if strings.TrimSpace(del.ID) == "" {
		s.Logger.Warn("refused a webhook with no delivery id",
			"forge", label, "definition", name, "event", del.Event)
		http.Error(w, "This delivery carried no "+deliveryHeaders(engine)[0]+" header, so it cannot "+
			"be made idempotent and was refused. Nothing was launched.", http.StatusBadRequest)
		return
	}

	d, err := s.Defs.GetByName(r.Context(), s.DefaultNamespace, name,
		// Unrestricted, and it has to be: a forge delivery carries no session, so there is no
		// principal to derive a scope from. The URL is the authorisation — signed configuration
		// handed to whoever holds the webhook secret, deliberately.
		model.AllOrganisations())
	if err != nil {
		if errors.Is(err, port.ErrNotFound) {
			// Named plainly. Anyone reaching this route already holds the shared secret, so there
			// is no enumeration to protect against — and a hook that fires into nothing is a
			// configuration error somebody has to be able to find.
			s.Logger.Warn("forge hook names no definition", "forge", label, "definition", name,
				"delivery", del.ID, "repository", del.Repository)
			http.Error(w, fmt.Sprintf("There is no definition called %q in namespace %q. "+
				"Nothing was launched. Check the last path element of the webhook URL.",
				name, s.DefaultNamespace), http.StatusNotFound)
			return
		}
		s.Logger.Error("forge hook lookup failed", "forge", label, "definition", name, "err", err)
		http.Error(w, "The definition could not be read. Nothing was launched.",
			http.StatusServiceUnavailable)
		return
	}

	// Does this definition accept this delivery at all? A pure function of the delivery and the
	// stored spec: nothing is recorded and a redelivery is refused identically.
	//
	// 200 and not 4xx for a refusal, which is the one counter-intuitive choice here. A refused
	// delivery is not an error: the hook is correctly configured and this event simply is not one
	// this definition answers. A 4xx would show the delivery red in the forge's settings for ever
	// and train somebody to ignore the colour that is supposed to mean something.
	if ok, why := d.Spec.Trigger.Accepts(model.Delivery{
		Event: del.Event, Ref: del.Ref, Action: del.Action,
	}); !ok {
		s.Logger.Info("forge hook delivery did not match the definition's trigger",
			"forge", label, "definition", name, "delivery", del.ID, "event", del.Event,
			"ref", del.Ref, "action", del.Action, "reason", why)
		writeHookOK(w, "Nothing was launched: "+why+".")
		return
	}

	// Which commit runs. Empty means the definition's own pinned revision, which is every case
	// except a trigger that opted into following the delivery.
	var revision string
	if d.Spec.Trigger.FollowRef {
		revision = del.Commit
		switch {
		case del.Fork:
			// The hole the ref filter cannot close.
			//
			// `followRef` is documented as "whoever can push to that repository chooses the code",
			// which is a decision an operator can weigh. A fork pull request is not that: anyone at
			// all may open one, its head branch is named in *their* copy, and normalising it to
			// `refs/heads/main` makes it match a `main` filter — so an outside contributor's commit
			// would run with the definition's machine SSH key and vault password.
			//
			// Refused rather than made configurable. A "run fork pull requests" switch is a switch
			// whose safe setting is off and whose failure is somebody else's code on your hosts;
			// the forges' own answer is a human pressing approve, which is a pending-approval state
			// and therefore the one thing this product will not store.
			s.Logger.Warn("forge hook refused a fork pull request on a definition that follows the ref",
				"forge", label, "definition", name, "delivery", del.ID,
				"repository", del.Repository, "head", del.ForkName)
			http.Error(w, fmt.Sprintf("%s runs the commit a delivery carries, and this pull request's "+
				"branch is in %s rather than in %s. krow does not run code from a fork: the branch "+
				"name in the payload says nothing about who owns it, so no ref pattern could refuse "+
				"it. Nothing was launched.",
				name, forkLabel(del), del.Repository), http.StatusForbidden)
			return
		case del.Deleted, revision == zeroCommit:
			// A deletion. The ref filter may well have admitted it, because the ref is a real
			// branch name; what is missing is a commit to build.
			s.Logger.Info("forge hook ignored a deletion",
				"forge", label, "definition", name, "delivery", del.ID, "ref", del.Ref)
			writeHookOK(w, "Nothing was launched: that delivery deleted "+
				model.ShortRef(del.Ref)+", so there is no commit to run.")
			return
		case revision == "":
			// Refused rather than falling back to the pinned revision. The definition says it runs
			// the delivery's commit; running a different one while reporting success would make the
			// screen a liar about the thing a pipeline exists to do.
			s.Logger.Warn("forge hook cannot follow the ref: the payload carries no commit",
				"forge", label, "definition", name, "delivery", del.ID, "event", del.Event)
			http.Error(w, fmt.Sprintf("%s runs the commit a delivery carries, and a %q payload "+
				"names none — only push and pull_request do. Nothing was launched. Either restrict "+
				"this definition's trigger to those events, or turn off following the ref.",
				name, del.Event), http.StatusBadRequest)
			return
		case !model.IsCommitSHA(revision):
			// The revision was taken out of the spec hash and out of validation with it.
			//
			// model.Validate constrains a *pinned* revision — full SHA, refuse a branch, refuse an
			// abbreviation — and this value never passes through it: it goes from a JSON field to
			// LaunchRequest.Revision to KROW_GIT_REVISION, which the clone script hands to
			// `git fetch … origin "$KROW_GIT_REVISION"` as a positional argument. git reads options
			// after positionals, so a value beginning `--upload-pack=` is a flag rather than a
			// refspec and runs a command inside the clone container.
			//
			// It is also what refuses Bitbucket's twelve-character short hash, which its pull
			// request payloads carry: a short SHA reaching `git fetch` is ambiguous, and the
			// refusal names the cause instead of leaving an opaque clone failure inside a pod.
			s.Logger.Warn("forge hook carried a commit that is not a full SHA",
				"forge", label, "definition", name, "delivery", del.ID, "revision", revision)
			http.Error(w, fmt.Sprintf("%s runs the commit a delivery carries, and this delivery's "+
				"commit is not a 40-character hexadecimal SHA. Nothing was launched.", name),
				http.StatusBadRequest)
			return
		}
	}

	// No parameters and no option overrides: a push is a machine trigger with nobody to prompt, so
	// the definition's own frozen values are what runs. Accepting either from a webhook body would
	// let whoever can reach the endpoint decide which hosts a play touches. The revision above is
	// the single deliberate exception, and it exists only because the definition opted into it.
	runID := apply.DeriveRunID(runSeed(engine, del.ID))

	launched, err := s.Applier.Launch(r.Context(), d, port.LaunchRequest{
		RunID: runID, Revision: revision, LaunchedBy: string(engine) + " webhook",
	})
	if err != nil {
		// AlreadyExists is the redelivery arriving, and it is a success: the run this delivery
		// asked for exists. Reported as 200 so the forge stops retrying — a 5xx here would have it
		// redeliver a request that has already had its effect.
		if isAlreadyLaunched(err) {
			s.Logger.Info("forge hook redelivered; the run already exists",
				"forge", label, "definition", name, "delivery", del.ID, "runID", runID)
			writeHookOK(w, "This delivery had already been acted on. One run exists for it, and a "+
				"second was not created.")
			return
		}
		s.Logger.Error("forge hook launch failed",
			"forge", label, "definition", name, "delivery", del.ID, "err", err)
		// The token is dropped on the floor here, unwritten and unused. It expires within the
		// hour and registers nothing in the meantime, so there is no cleanup owed — which is the
		// whole reason the Secret is written after the Job rather than before it.
		// 503 rather than 500, and it is the one failure where a redelivery is wanted: the cluster
		// was unreachable, so nothing ran and the forge retrying is exactly the right behaviour.
		http.Error(w, "Nothing was launched: "+err.Error(), http.StatusServiceUnavailable)
		return
	}

	s.Logger.Info("forge hook launched a definition",
		"forge", label, "definition", name, "delivery", del.ID, "event", del.Event,
		"repository", del.Repository, "ref", del.Ref,
		// Empty when the pinned revision ran, which is what distinguishes the two regimes in a log
		// somebody is reading months later.
		"revision", revision,
		"namespace", launched.Namespace, "job", launched.JobName)
	// The commit is named in the reply, because the reply is read in the forge's delivery log next
	// to the push that caused it — and "did my commit actually build?" is the question being asked.
	msg := "Launched " + launched.JobName + " in " + launched.Namespace + "."
	if revision != "" {
		msg += " Running commit " + revision + "."
	}
	writeHookOK(w, msg)
}

// runSeed keeps two forges' delivery ids from colliding into one run.
//
// GitHub's seed is the bare delivery id and stays that way: hooks configured before the other two
// engines existed are already live, and changing the derivation would let one redelivery through as
// a second run at the moment of the upgrade.
//
// The other two are prefixed with the engine, because two forges pointed at one definition can
// perfectly well hand out the same delivery id — and a collision there is a delivery that answers
// 200 saying the run already exists, having launched nothing.
func runSeed(engine model.ForgeEngine, delivery string) string {
	if engine == model.ForgeGitHub {
		return delivery
	}
	return string(engine) + ":" + delivery
}

// forkLabel names the head repository for the refusal, or says the payload did not name one.
func forkLabel(del hookDelivery) string {
	if del.ForkName != "" {
		return del.ForkName
	}
	return "a repository the payload does not name"
}

// deliveryHeaders is the header each forge puts its per-delivery id in, most specific first.
//
// Bitbucket needs two: Cloud sends X-Request-UUID, Server sends X-Request-Id. X-Hook-UUID is
// deliberately absent from the list — it identifies the *hook* and is identical on every delivery,
// so using it would collapse every push onto one run id and launch exactly once, for ever.
func deliveryHeaders(engine model.ForgeEngine) []string {
	switch engine {
	case model.ForgeGitLab:
		return []string{"X-Gitlab-Event-UUID", "X-Gitlab-Webhook-UUID"}
	case model.ForgeBitbucket:
		return []string{"X-Request-UUID", "X-Request-Id"}
	}
	return []string{"X-GitHub-Delivery"}
}

func firstHeader(r *http.Request, names []string) string {
	for _, n := range names {
		if v := strings.TrimSpace(r.Header.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

// decodeDelivery turns one forge's request into the shared shape.
func decodeDelivery(engine model.ForgeEngine, r *http.Request) (hookDelivery, error) {
	id := firstHeader(r, deliveryHeaders(engine))
	switch engine {
	case model.ForgeGitLab:
		return decodeGitLab(r, id)
	case model.ForgeBitbucket:
		return decodeBitbucket(r, id)
	default:
		return decodeGitHub(r, id)
	}
}

// --- GitHub ---------------------------------------------------------------

type githubEvent struct {
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Ref         string `json:"ref"`
	After       string `json:"after"`
	Action      string `json:"action"`
	PullRequest struct {
		Head struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	} `json:"pull_request"`
}

func decodeGitHub(r *http.Request, id string) (hookDelivery, error) {
	event := r.Header.Get("X-GitHub-Event")
	// The ping is answered before the body is parsed, because a ping payload has nothing in it this
	// receiver needs and a stricter decode would turn a configuration check into a red delivery.
	if event == "ping" {
		return hookDelivery{ID: id, Event: event, Ping: true}, nil
	}
	var e githubEvent
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		return hookDelivery{}, err
	}

	ref := e.Ref
	if ref == "" && e.PullRequest.Head.Ref != "" {
		// A pull request's ref is a bare branch name, normalised to the push spelling so one
		// pattern covers both events.
		ref = "refs/heads/" + e.PullRequest.Head.Ref
	}
	commit := e.After
	if commit == "" {
		commit = e.PullRequest.Head.SHA
	}
	head := e.PullRequest.Head.Repo.FullName
	// Empty head repo counts as a fork. GitHub omits it when the fork has been deleted, and "the
	// payload did not say" must not resolve to "same repository" on the one check standing between
	// an outside contributor and a machine SSH key.
	fork := head == "" && e.PullRequest.Head.SHA != "" ||
		head != "" && !strings.EqualFold(head, e.Repository.FullName)

	return hookDelivery{
		ID: id, Event: event, Ref: ref, Commit: commit,
		Repository: e.Repository.FullName, Fork: fork, ForkName: head,
		Action: e.Action,
	}, nil
}

// --- GitLab ---------------------------------------------------------------

type gitlabEvent struct {
	ObjectKind string `json:"object_kind"`
	Ref        string `json:"ref"`
	After      string `json:"after"`
	// CheckoutSHA is what a tag push carries instead of a useful `after`.
	CheckoutSHA string `json:"checkout_sha"`
	Project     struct {
		PathWithNamespace string `json:"path_with_namespace"`
	} `json:"project"`
	ObjectAttributes struct {
		Action          string `json:"action"`
		SourceBranch    string `json:"source_branch"`
		SourceProjectID int64  `json:"source_project_id"`
		TargetProjectID int64  `json:"target_project_id"`
		LastCommit      struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`
}

func decodeGitLab(r *http.Request, id string) (hookDelivery, error) {
	var e gitlabEvent
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		return hookDelivery{}, err
	}
	event := gitlabEventName(r.Header.Get("X-Gitlab-Event"), e.ObjectKind)

	ref, commit := e.Ref, e.After
	if commit == "" {
		commit = e.CheckoutSHA
	}
	fork := false
	if e.ObjectAttributes.SourceBranch != "" {
		ref = "refs/heads/" + e.ObjectAttributes.SourceBranch
		commit = e.ObjectAttributes.LastCommit.ID
		// GitLab numbers projects, so a merge request whose source project is not the target
		// project is the fork case. Both ids are present on the hook payload; a zero source id is
		// treated as a fork for the same reason GitHub's empty head repo is.
		fork = e.ObjectAttributes.SourceProjectID != e.ObjectAttributes.TargetProjectID
	}
	// A branch deletion sends the null object id in `after`, exactly as git does.
	return hookDelivery{
		ID: id, Event: event, Ref: ref, Commit: commit,
		Repository: e.Project.PathWithNamespace,
		Fork:       fork, ForkName: forkNameFor(fork, e),
		// GitLab's merge request action — `open`, `update`, `close`, `merge` — is the direct
		// equivalent of GitHub's, so one action filter reads the same on both.
		Action: e.ObjectAttributes.Action,
	}, nil
}

func forkNameFor(fork bool, e gitlabEvent) string {
	if !fork {
		return ""
	}
	// GitLab's merge request payload names the source project only by id on the hook body, so
	// there is nothing better to show than that id — and saying which id is still more useful than
	// saying nothing.
	return fmt.Sprintf("GitLab project %d", e.ObjectAttributes.SourceProjectID)
}

// gitlabEventName maps GitLab's header onto the vocabulary model.TriggerSpec accepts.
//
// Mapped rather than passed through, so one definition's ref patterns and event names mean the same
// thing whichever forge delivers them — "Merge Request Hook" would otherwise be an event name a
// krow trigger can never be written for, since model.TriggerSpec's set is closed.
func gitlabEventName(header, objectKind string) string {
	switch strings.ToLower(strings.TrimSpace(header)) {
	case "push hook", "tag push hook":
		return "push"
	case "merge request hook":
		return "pull_request"
	case "note hook":
		return "issue_comment"
	case "pipeline hook":
		return "workflow_run"
	case "release hook":
		return "release"
	case "deployment hook":
		return "deployment"
	}
	// The body's object_kind is already GitLab's own snake_case name for the event, and it is the
	// better fallback: an unrecognised header at least yields something a log can be read against.
	if objectKind != "" {
		return objectKind
	}
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(header), " ", "_"))
}

// --- Bitbucket ------------------------------------------------------------

type bitbucketEvent struct {
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Push struct {
		Changes []struct {
			// New is null when the change deleted the branch or tag.
			New *struct {
				Name   string `json:"name"`
				Type   string `json:"type"`
				Target struct {
					Hash string `json:"hash"`
				} `json:"target"`
			} `json:"new"`
			Old *struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"old"`
		} `json:"changes"`
	} `json:"push"`
	PullRequest struct {
		Source struct {
			Branch struct {
				Name string `json:"name"`
			} `json:"branch"`
			Commit struct {
				Hash string `json:"hash"`
			} `json:"commit"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		} `json:"source"`
	} `json:"pullrequest"`
}

func decodeBitbucket(r *http.Request, id string) (hookDelivery, error) {
	key := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Event-Key")))
	if key == "diagnostics:ping" {
		return hookDelivery{ID: id, Event: "ping", Ping: true}, nil
	}
	var e bitbucketEvent
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		return hookDelivery{}, err
	}
	del := hookDelivery{
		ID: id, Event: bitbucketEventName(key), Repository: e.Repository.FullName,
		// Bitbucket puts the action in the event key rather than the body, so it is read back out of
		// it: `pullrequest:created` is the event `pull_request` and the action `created`. Derived
		// here and not left empty, because an empty action makes an action filter refuse every
		// delivery — which would make the field silently GitHub-only.
		Action: bitbucketAction(key),
	}

	if len(e.Push.Changes) > 0 {
		change := e.Push.Changes[0]
		switch {
		case change.New != nil:
			del.Ref = bitbucketRef(change.New.Type, change.New.Name)
			del.Commit = change.New.Target.Hash
		case change.Old != nil:
			// A deletion. The ref is taken from the old side so the message can say which branch
			// went, and no commit is offered.
			del.Ref = bitbucketRef(change.Old.Type, change.Old.Name)
			del.Deleted = true
		}
		return del, nil
	}

	if src := e.PullRequest.Source; src.Branch.Name != "" {
		del.Ref = "refs/heads/" + src.Branch.Name
		// Bitbucket sends a twelve-character short hash here. It is passed on unchanged and refused
		// by the full-SHA check, which names the cause — silently expanding it would mean resolving
		// against the forge and racing a second push.
		del.Commit = src.Commit.Hash
		head := src.Repository.FullName
		del.ForkName = head
		del.Fork = head == "" && src.Commit.Hash != "" ||
			head != "" && !strings.EqualFold(head, e.Repository.FullName)
	}
	return del, nil
}

// bitbucketAction is the part of `X-Event-Key` after the colon, or "" for the events whose key names
// no action at all.
//
// `repo:push` is excluded deliberately: `push` is the event, not an action, and returning it would
// mean a filter written as `actions: [push]` worked on Bitbucket and on nothing else.
func bitbucketAction(key string) string {
	if key == "repo:push" {
		return ""
	}
	_, rest, ok := strings.Cut(key, ":")
	if !ok {
		return ""
	}
	return rest
}

func bitbucketRef(kind, name string) string {
	if strings.EqualFold(kind, "tag") || strings.EqualFold(kind, "annotated_tag") {
		return "refs/tags/" + name
	}
	return "refs/heads/" + name
}

// bitbucketEventName maps `X-Event-Key` onto krow's vocabulary, for the reason gitlabEventName is
// mapped: model.TriggerSpec's event set is closed, so `repo:push` could never be written into a
// trigger.
func bitbucketEventName(key string) string {
	switch {
	case key == "repo:push":
		return "push"
	case strings.HasPrefix(key, "pullrequest:"):
		return "pull_request"
	case strings.HasPrefix(key, "repo:commit_comment"), strings.HasPrefix(key, "issue:comment"):
		return "issue_comment"
	}
	_, rest, ok := strings.Cut(key, ":")
	if !ok {
		return key
	}
	return rest
}

// isAlreadyLaunched reports whether the apiserver refused the Job because it exists — a redelivery of
// a hook that already launched. Typed rather than matched on the text (audit MAINT-9): the applier's
// sentence around the apiserver's error is free to change, and a wording drift here would answer the
// forge 503 and have it retry a request that already had its effect.
func isAlreadyLaunched(err error) bool {
	return errors.Is(err, port.ErrAlreadyExists)
}

// writeHookOK answers a forge in plain text.
//
// Plain text and not HTML: the reader is a delivery log in the forge's settings, which shows the
// body verbatim to whoever is debugging the hook. Saying what happened there is the difference
// between a hook somebody can fix and one they disable.
func writeHookOK(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(msg + "\n"))
}
