/*
   Copyright 2021 Joseph Cumines

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package pabt

import (
	"sync"
	"sync/atomic"

	bt "github.com/joeycumines/go-behaviortree"
)

type (
	// State models the underlying control implementation.
	State[T Condition] interface {
		// Variable must look up a variable based on it's uniquely-identifiable key and return it's current value, or
		// return an error to be propagated by the planning / bt implementation.
		Variable(key any) (value any, err error)

		// Actions must instance and return all viable actions to achieve a given failed constraint, or return an
		// error to be propagated by the planning / bt implementation.
		Actions(failed T) ([]Action[T], error)
	}

	// IState is an alias for a [State] without a more-specific [Condition] type.
	IState = State[Condition]

	// Action models a templated action to achieve a failed condition.
	Action[T Condition] interface {
		// Conditions may be used to indicate that at least one of the returned [Conditions] must match / pass prior to
		// executing this action, unless none are returned, indicating that there are no conditions for this action.
		Conditions() []Conditions[T]

		// Effects must return [Effects], comprised of 1-n [Effect] values, modeling what this action achieves.
		Effects() Effects

		// Node must return the actual logic / behavior for this action, as a behavior tree node.
		//
		// "Async" nodes (nodes that return a [bt.Running] status) are allowed, but may have some impact on (re)planning
		// behavior, depending on how (and when) condition-affecting changes are applied to the [State]. Additionally,
		// remember that the outcome of a running async node is never guaranteed to be consumed, be they [bt.Success],
		// [bt.Failure], or an error. One approach to ensure handling of errors is to propagate them via a guard node,
		// in a [bt.Sequence], as a (preceding) sibling of [Plan.Node].
		Node() bt.Node
	}

	// IAction is an alias for an [Action] without a more-specific [Condition] type.
	IAction = Action[Condition]

	// Variable models a unique variable within the [State], identifiable by means of a comparable key.
	// The variable mechanism is how [Condition] and [Effect] values interact with the [State].
	Variable interface {
		// Key returns the unique variable identifier which may be any comparable / mappable type.
		Key() any
	}

	// Condition models a constraint on a uniquely identifiable variable within the [State].
	//
	// Note that values of this type will be passed into [State.Actions] as-is, in order to facilitate handling of
	// condition and/or failure specific action templating behavior. Failure-specific behavior MAY require stateful
	// conditions or similar, along with a way to differentiate calls to [Condition.Match] with values from the actual
	// state ([State.Variable]) vs values from effects ([Effect.Value]).
	Condition interface {
		Variable

		// Match returns true if the given value (which should be for the same variable identified by Key) matches /
		// passes the constraint, or false if it fails.
		Match(value any) bool
	}

	// Effect models the expected changed in value of a state variable for a given action.
	Effect interface {
		Variable

		// Value must return the new value expected for the variable identified by Key (NOTE doesn't guarantee it).
		Value() any
	}

	// Conditions maps 1-n constraints against a distinct set of uniquely identifiable state variables.
	//
	// All [Condition] values must pass ([Condition.Match]) for these [Conditions] to pass. Each [Condition] must be
	// for a distinct variable, meaning no duplicate keys are allowed.
	Conditions[T Condition] []T

	// IConditions is an alias for a [Conditions] without a more-specific [Condition] type.
	IConditions = Conditions[Condition]

	// Effects maps 1-n changes for an [Action] against a distinct set of uniquely-identifiable state variables.
	//
	// All of each [Action]'s effects (on relevant state space variables) must be mapped, i.e. no side effects.
	// Each [Effect] must be for a distinct variable, meaning no duplicate keys are allowed.
	Effects []Effect

	// Plan models the planning implementation, see the [New] factory function for initialisation.
	Plan[T Condition] struct {
		config[T]
		root    *node[T]
		running bool // running due to an Action.Node tick?

		// ids allocates occurrence identities for this plan's objects.
		ids *identity

		// revision is the plan's structural version. It increases once per
		// structural change so a consumer can tell that a fact recorded at one
		// revision describes a different structure than a later read.
		revision atomic.Uint64

		// capture is the capture published for the tick in progress, or nil.
		// The tick gate means at most one exists at a time.
		capture atomic.Pointer[tickCapture[T]]

		// gate serializes captured ticks so two ticks never observe each
		// other's half-built state.
		gate sync.Mutex

		// construction holds the callbacks read while the plan was built. They
		// are kept apart from tick callbacks because they describe a world that
		// never ticked.
		construction []CallbackEvidence

		// stale records that a search miss invalidated the current refinement.
		// It is consumed by the tick boundary (tickOnce), never by bt(): bt()
		// is also called by inspection paths that may already hold
		// go-behaviortree's non-reentrant valueSync lock, where init() would
		// deadlock. rebuildCount bounds consecutive rebuilds that the world
		// did not justify: a new condition-visible state resets the budget.
		stale               bool
		rebuildCount        int
		lastRebuildRevision StateRevision
	}

	// IPlan is an alias for a [Plan] without a more-specific [Condition] type.
	IPlan = Plan[Condition]

	// Option models a planner configuration option and is used by [New] / option implementations.
	Option[T Condition] interface {
		applyOption(c *config[T]) error
	}

	// IOption is an alias for an [Option] without a more-specific [Condition] type.
	IOption = Option[Condition]

	config[T Condition] struct {
		state State[T]
		goal  []Conditions[T]

		// views, observer, and verifier configure the capture boundary. views
		// always holds a provider, defaulting to the explicit live one; observer
		// and verifier are nil unless an option supplies them.
		views    TypedStateViewProvider[T]
		observer ExecutionObserver
		verifier TransitionVerifier
	}

	// node is 1-1 with a bt node, with additional embedded metadata and links to handle the traversal behavior
	// necessary to implement the planning algorithm, such as conflict resolution.
	node[T Condition] struct {
		// these are set with relevant context for each node

		goal          *goal[T]          // goal links to the root goal and will always be set (has the State etc)
		ppa           *ppa[T]           // ppa links the root of the pre-post condition tree
		action        *action[T]        // action links to the action tree with any conditions guarding the node itself
		preconditions *preconditions[T] // preconditions links to the root formed for a Conditions from an action
		precondition  *precondition[T]  // precondition links to a leaf Condition

		// node will be non-nil for leaf nodes
		node bt.Node
		// tick will be set for all group nodes
		tick bt.Tick

		// typ is the explicit node type, set at construction time, used by nodeType() as a fast path
		// before falling back to heuristic detection. This field survives copy() and tree mutations,
		// unlike the heuristic which relies on context pointers that become stale.
		typ NodeType

		// id identifies this node instance for the life of the plan. It is
		// assigned once and is not affected by copy() or by a structural move,
		// which is what lets a consumer follow one node across a reorder.
		id OccurrenceID

		// lineage names the occurrence this node was copied from, for the one
		// derivation the planner performs.
		lineage LineageID

		status *NodeStatus

		frame *FrameInfo

		// these node links form the actual tree

		parent, first, last, prev, next *node[T]
	}

	// contextual models for node, note that the root fields link to the node instance for each subtree
	// the root link is primarily used to modify the tree during conflict resolution

	goal[T Condition] struct {
		root    *node[T]
		state   State[T]
		running *bool
		or      []*preconditions[T]

		// plan owns this goal's tree. It is the route from any node back to the
		// plan's identity, revision, and active capture.
		plan *Plan[T]
	}
	ppa[T Condition] struct {
		root    *node[T]
		post    *node[T]
		actions []*action[T]
	}
	action[T Condition] struct {
		root    *node[T]
		node    *node[T]
		effects map[any]Effect
		or      []*preconditions[T]

		// id identifies this action instance for the life of the plan.
		id OccurrenceID

		// postconditionID is the condition whose failure caused this action to
		// be generated, which is the post-condition this action must achieve.
		postconditionID OccurrenceID

		// cache holds application-derived facts read while a capture was
		// active, so inspecting the plan makes no further application calls.
		cache *actionCache
	}
	preconditions[T Condition] struct {
		root *node[T]
		and  map[any]*precondition[T]
	}
	precondition[T Condition] struct {
		root      *node[T]
		condition T
		status    bt.Status

		// id identifies this condition instance for the life of the plan.
		id OccurrenceID

		// key is the condition's key, read once when the condition was
		// created, so inspection does not call back into the application.
		key any

		// expected and expectedKnown hold the value the application declared
		// through [Expecting]. An absent declaration is reported as unknown
		// rather than inferred from key.
		expected      any
		expectedKnown bool

		// captured reports that this condition was created while a capture was
		// active, so its cached facts are present and may be rendered without
		// calling the application.
		captured bool

		// postNodeID is the node that re-evaluates this condition after the
		// action tree runs.
		postNodeID OccurrenceID

		// ticked reports whether the condition has been evaluated at least once
		// in the current tree.
		ticked bool
	}
)

// INew is an alias for the [New] factory function without a more-specific [Condition] type.
func INew(state IState, goal []IConditions, opts ...IOption) (*IPlan, error) {
	return New(state, goal, opts...)
}

// New constructs a new [Plan], which provides a BT ([Plan.Node]) that will attempt to achieve the given goal, within
// the given state space / using the given [State] implementation. Note that goal is simply a slice of 1-n success
// [Conditions], at least one of which must eventually match, in order for the planning BT to succeed. An error will be
// returned for any invalid configuration.
//
// WARNING: Mutating the goal after this call may result in undefined behavior.
func New[T Condition](
	state State[T],
	goal []Conditions[T],
	opts ...Option[T],
) (*Plan[T], error) {
	return newPlan[T](state, goal, false, opts...)
}

// Node returns the [Plan] as a behavior tree node.
func (p *Plan[T]) Node() bt.Node { return p.bt }

// Running returns true if the [Plan]'s last tick returned [bt.Running] as the
// result of an [Action.Node] tick, otherwise false.
// It may only be called between ticks of the root [Plan.Node], i.e. not
// concurrently with ticking the root [Plan.Node].
// The purpose of this method is to (optionally) facilitate faster planning, by
// providing an indicator that the ticker implementation may immediately
// re-tick the [Plan.Node], while this method returns false.
func (p *Plan[T]) Running() bool {
	return p.running
}

func (p *Plan[T]) init() (err error) {
	p.root = &node[T]{
		goal:   &goal[T]{state: p.state, running: &p.running, plan: p},
		status: &NodeStatus{},
		id:     p.mint(),
	}
	p.root.goal.root = p.root
	p.root.goal.or, err = p.root.generateOr(p.goal)
	if err != nil {
		p.root = nil
		return
	}
	if len(p.root.goal.or) > 1 {
		p.root.typ = NodeTypeGoalSelector
	} else {
		p.root.typ = NodeTypeGoalRoot
	}
	p.bump()
	return
}
func (p *Plan[T]) bt() (bt.Tick, []bt.Node) {
	if p.root == nil {
		if err := p.init(); err != nil {
			return func(children []bt.Node) (bt.Status, error) { return bt.Failure, err }, nil
		}
	}
	var (
		node           = p.root
		tick, children = node.bt()()
	)
	return func(children []bt.Node) (status bt.Status, err error) {
		defer func() {
			if p.root != nil && p.root.status != nil {
				// One publish, so a reader never sees a tick count paired with
				// the status of a different tick.
				p.root.status.record(status)
			}
		}()
		p.running = false
		status, err = tick(children)
		if err != nil || status != bt.Failure {
			return
		}
		cf, ok := p.root.search()
		if !ok {
			// No failed unexpanded precondition found: the tree is fully
			// expanded and an action failed for another reason, which means an
			// older refinement may no longer be valid. Flag the tree stale;
			// tickOnce rebuilds at the next tick boundary, outside any
			// go-behaviortree value traversal.
			p.stale = true
			status = bt.Failure
			return
		}
		err = cf.expand()
		if err != nil {
			return
		}
		cf.root.ppa.resolve()
		status = bt.Running
		return
	}, children
}
