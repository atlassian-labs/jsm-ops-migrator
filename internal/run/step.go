package run

import (
	"context"
	"iter"
	"maps"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// A Step is one entity's part of the migration, such as users or teams.
//
// An item is exactly one call: a team that needs a create, Operations
// enabled and three batches of members is five items, each depending on the
// one it needs. That gives every write its own journal entry, so a run that
// stops knows exactly which calls were made. An item that needs no call (a
// map to an object that already exists, a skip or a manual task) is an item
// too, so the plan shows it and the items that depend on it get its JSM
// object.
type Step interface {
	// Name is stable across versions: it starts every item key and so every
	// message ID, which acceptance files name. It is snake_case.
	Name() string

	// Read reads the step's part of one side into the snapshot; see
	// discover.Reader. A step that changes what it writes there implements
	// discover.Versioned, so no read in the older format is reused.
	Read(ctx context.Context, side review.Side, w *discover.Writer) error

	// Plan turns both snapshots and the mappings of earlier runs into items.
	// It returns an error only when it cannot plan at all; a problem with
	// one object is a message on its item.
	Plan(ctx context.Context, in PlanInput) (Planned, error)

	// Apply makes the item's one call. deps holds the result of every item
	// it depends on, failed ones included, and the step decides from them
	// whether to make the call: the engine never skips a call. An error is
	// for the call Apply made; messages.Classify gives its class, and
	// httperr.ErrUnknownOutcome means the call may have taken effect.
	Apply(ctx context.Context, it review.Item, deps Results) (Outcome, error)

	// Lookup says whether the call of an item whose outcome is unknown took
	// effect, and what it made: a call JSM did not answer, or a create that
	// answered without naming its object. jsmAtPlan is the JSM read the
	// run compares with: the one the plan was built from, or a newer
	// complete one that the workspace had when the run started. It tells an
	// object that was there before the run from one made since, where JSM
	// allows two objects with the same name. An object that matches the
	// item but is not in it may be what this run made, or what someone
	// else made since. The step decides whether that is enough to say that
	// the call took effect, and answers LookupUnattributed with a Note
	// where it is not: the object it names is recorded as the one the
	// item's call ended with
	// (Mapping.Called).
	Lookup(ctx context.Context, it review.Item, deps Results, jsmAtPlan *discover.Snapshot) (Lookup, error)
}

// PlanInput is what a step plans from.
type PlanInput struct {
	ChooseDefault  DefaultChooser
	PagerDuty, JSM *discover.Snapshot
	// Earlier holds items planned by preceding steps. A dependent step
	// can distinguish a proposed verification from an inventory-only row.
	Earlier map[string]review.Item
	// Mappings are the JSM objects earlier runs migrated PagerDuty objects
	// to, or linked them with. A step plans a map item for an object found
	// here instead of creating it again.
	Mappings Mappings
}

// DefaultChooser returns a policy ID only after separate confirmation.
// An empty answer keeps the existing routing rule and generated objects.
type DefaultChooser func(context.Context, DefaultReview) (string, error)

type DefaultReview struct {
	Team, Current, Schedule string
	Options                 []DefaultOption
}

type DefaultOption struct {
	Policy, Label string
	Recommended   bool
}

// TeamReviewer is a step whose plan takes the operator's choice of Atlassian
// team for a PagerDuty team. The team review asks it for the teams to choose
// for.
type TeamReviewer interface {
	// TeamSubjects are the PagerDuty teams of in, each with what a plan from
	// in proposes for it and the Atlassian teams it can be linked to.
	TeamSubjects(ctx context.Context, in PlanInput) ([]review.TeamSubject, error)
}

// Planned is what a step planned.
type Planned struct {
	// A non-nil slice refreshes the schedule report even when no schedules remain.
	SchedulePreviews []review.SchedulePreview
	// Items start with the step's name: "<step>/<id>", built from PagerDuty
	// IDs, so the same object has the same key in every plan version. An
	// item may depend on items of any step.
	Items []review.Item
	// Messages are about one of the step's items, named by Item, or about
	// the step as a whole, with no Item.
	Messages []messages.Message
}

// Outcome is what Apply did.
type Outcome struct {
	// Receipt contains private, step-specific evidence for future plans.
	// Supply only sanitized data, never a raw API response. It is encrypted
	// with the successful journal entry and excluded from reports.
	Receipt []byte `json:"-"`
	// Expired means a time-bounded item ended before its turn. No call
	// was made and the step supplies an explanation instead of a link.
	Expired bool
	// Pending leaves a verification for resume. An update that already
	// tried to read back its effect can also request a later lookup.
	Pending bool
	// Declined means the step made no call: because of what an item it
	// depends on gave, because of what it read in JSM before the call, or
	// because the run was stopped before the call was sent. Its Messages
	// say which, where it is not the first. The zero Outcome is a call that
	// was made.
	Declined bool
	// UpdateMismatch means the call was sent but its result contradicts
	// the approved update. Messages explain the discrepancy.
	UpdateMismatch bool
	// UpdateObserved records that readback proved the update reached its
	// reviewed target even if verification failed or is pending. This is evidence for
	// a later check, never a successful mapping or a dependency result.
	UpdateObserved bool
	// JSM is the object the call created or changed. It is saved in the
	// mapping with the item's PagerDuty object, so a create of an item with
	// one must name it: without it, the next plan would create the object
	// again, so the engine looks it up instead, and the item stays unknown
	// until something names it or a lookup confirms the effect has expired.
	JSM       *review.Ref
	Status    int
	RequestID string
	// LastCoverageEnd is the exclusive end of the last staffed interval
	// a live check verified. Zero means no coverage was verified.
	LastCoverageEnd time.Time
	// Messages are about the item.
	Messages []messages.Message
}

// Result is how an item's turn in a run ended, as the items that depend on
// it see it.
type Result struct {
	State review.EntryState
	// Partial means a failed call reported some success. Its effects may
	// still become visible to a dependent item.
	Partial bool
	// JSM is the item's object: the one its call created or changed, or the
	// one a map item links to. It is nil unless State is review.Done.
	JSM *review.Ref
	// Only a fresh verification can supply this. Never replay a deadline
	// from the journal when a dependent write resumes.
	LastCoverageEnd time.Time
}

// Results are the results of the items an item depends on, by key.
type Results map[string]Result

// LookupOutcome is what a lookup found.
type LookupOutcome int

const (
	// LookupUnknown means the lookup could not tell. The zero value, so a
	// lookup that says nothing never leads to a second call.
	LookupUnknown LookupOutcome = iota
	// LookupFound means the call took effect; Lookup.JSM is the object.
	LookupFound
	// LookupNotFound means the effect of the call was absent from the lookup.
	// An absent object is insufficient evidence to resend a create.
	LookupNotFound
	// LookupUnattributed means objects in JSM match the item and nothing
	// says whether the call made one of them: an object like the one the
	// call makes can be someone else's. It is LookupUnknown to the engine,
	// so nothing is linked and nothing is sent again, with one difference:
	// the operator may skip a create that JSM did not acknowledge, which
	// ends the item as failed and leaves the objects to a new plan. As
	// LookupUnknown the item could end only once someone changed objects
	// that may not be the run's, and as LookupNotFound the run record would
	// say that the operator verified that no object was made. The new plan
	// has to be built from a new JSM read, as the item's entry tells the
	// operator: the skip saves no link, so nothing tells a step that plans
	// from an earlier read that the site has those objects. The engine
	// blocks the create in a plan built from the JSM read the run compared
	// with, or from an earlier one (jsm_read_older_than_skip).
	LookupUnattributed
	// LookupUnreadable means JSM has no call that reads the effect, so no
	// lookup will ever tell. A step answers it only for an update that
	// changes nothing when sent twice. The engine sends such an update
	// again after the delay and within the attempts of LookupNotFound, and
	// its messages say that the outcome was never known. For any other
	// action it is LookupUnknown.
	LookupUnreadable
	// LookupExpired ends a time-bounded create without attributing a
	// historical write. Its effect cannot outlive the expired interval.
	// The step must explain this in Note. No object is linked or retried.
	LookupExpired
	// LookupNotApplied identifies an unchanged target of a non-repeatable
	// update. Recheck after the consistency delay, then fail without resending.
	LookupNotApplied
	// LookupMismatch means a non-repeatable update left contradictory
	// evidence. Fail without linking the object or repeating the request.
	LookupMismatch
	// LookupUnconfirmed is an inconclusive read of a non-repeatable
	// update. Stop waiting after the consistency delay without resending.
	LookupUnconfirmed
)

// Lookup is what Step.Lookup found.
type Lookup struct {
	Outcome LookupOutcome
	JSM     *review.Ref
	// UpdateObserved has the same meaning as in Outcome for a failed check.
	UpdateObserved bool
	// ObservedNote replaces Note when an unconfirmed update is finally
	// settled and this or an earlier read proved it reached its target.
	ObservedNote string
	// Note is why a lookup that worked cannot tell, and what the operator
	// can do about it in JSM, in full sentences. The engine adds it to the
	// item's entry as the step's reason; returned as an error, the same
	// reason is reported as a lookup that failed. It goes with LookupUnknown
	// and LookupUnattributed, explains a non-repeatable update or expiry,
	// or reports what was verified on update recovery. It leaves the
	// skip to the engine, which offers
	// it only where it is open: the step cannot know whether JSM
	// acknowledged the create.
	Note string
}

// Mapping links one PagerDuty object to the JSM object a run migrated it to.
type Mapping struct {
	PagerDuty, JSM review.Ref
	// RunID binds related receipts to the same approved operation.
	RunID string
	// Item is the key of the item that made the link.
	Item string
	// Called reports that an item with this key, a create or an update,
	// ended done with this JSM object in an earlier run: its step answered
	// for the call, having sent it or found its effect in place, or a Lookup
	// named the object where the call's answer was lost or named none. So a
	// create that a lookup completed counts, and Called is only as sure as
	// that step's Lookup. A verify never counts, and neither does a map,
	// which makes no call: a link that only they have made is to an object
	// the runs found and left as it was. Called holds for the key and the
	// object together: once a later item links the PagerDuty object to
	// another JSM object, what the key made before does not count for that
	// one, and an object that a run made does not count under the key of
	// another item. A step that would change or remove an object asks this
	// first.
	Called bool
	// NewerThanJSMRead is the ID of a JSM read that the link is newer than:
	// the read that the run which wrote the link last compares its lookups
	// with (RunInfo.JSMRead), from its start to its end, however often it
	// is resumed. That is the read the run's plan was built from or, for a
	// plan with calls, the latest complete JSM read of the same steps and
	// read formats that the workspace had when the run started, which can
	// be newer. A JSM read with an ID up to and including this one was made
	// before that run started, so it shows nothing the run did and cannot
	// hold an object the run made. A step that misses the link's object in
	// such a read has not learned that the object is gone, and must not
	// plan to make it again. The comparison holds in this direction only: a
	// higher ID does not say that the read was made after the run ended. A
	// read made with another set of steps, such as those of plan
	// --contacts, between the run's read and its start has a higher ID and
	// is still from before the run. It is 0, which no read has, when the
	// run or its read is not known. Such a link says nothing about any
	// read, so a step compares only when the field is not 0.
	NewerThanJSMRead int64
}

// Mappings are the links earlier runs made.
type Mappings struct {
	byPD     map[mappingKey]Mapping
	attempts map[string]Attempt
}

// Attempt describes a journaled write, independently of any successful link.
// On failure JSM is set only when the step observed the reviewed update.
type Attempt struct {
	// Receipt is absent for old calls and outcomes recovered by lookup.
	Receipt     []byte `json:"-"`
	Item, RunID string
	PlanVersion int
	JSMRead     int64
	// LastReadAtStart includes both sides, even snapshots newer than the
	// selected plan. For older workspaces the boundary is the upgrade.
	LastReadAtStart int64
	State           review.EntryState
	JSM             review.Ref
}

// LatestAttempt compares plan versions, since a migration version runs only
// once and workstation clock changes can reorder run timestamps.
func (m Mappings) LatestAttempt(keys ...string) Attempt {
	var last Attempt
	for _, k := range keys {
		if a := m.attempts[k]; a.PlanVersion > last.PlanVersion {
			last = a
		}
	}
	return last
}

type mappingKey struct{ pdType, pdID, jsmType string }

// Find returns the JSM object of type jsmType that pd was migrated to.
func (m Mappings) Find(pd review.Ref, jsmType string) (review.Ref, bool) {
	l, ok := m.Link(pd, jsmType)
	return l.JSM, ok
}

// Link includes the run and call evidence for the current mapping.
func (m Mappings) Link(pd review.Ref, jsmType string) (Mapping, bool) {
	l, ok := m.byPD[mappingKey{pd.Type, pd.ID, jsmType}]
	return l, ok
}

// Len is how many links there are.
func (m Mappings) Len() int { return len(m.byPD) }

// All returns the recorded links, including those whose source has since disappeared.
func (m Mappings) All() iter.Seq[Mapping] { return maps.Values(m.byPD) }
