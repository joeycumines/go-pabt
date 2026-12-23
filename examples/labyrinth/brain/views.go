//go:build example

package brain

import (
	"fmt"
	"reflect"

	"github.com/joeycumines/go-pabt"
	"github.com/joeycumines/go-pabt/examples/labyrinth/maze"
)

// ViewProvider is a pabt.TypedStateViewProvider over the world view. It opens
// views over an immutable copy of the condition-visible world values, so a
// view's revision bounds its condition reads and the before/after revisions
// bracket each action. Action discovery and execution read the live world by
// design: actions mutate that world, and the next view snapshots the result.
type ViewProvider struct {
	state *State
}

// NewViewProvider builds a provider over the given state.
func NewViewProvider(s *State) *ViewProvider {
	return &ViewProvider{state: s}
}

// conditionValues are the immutable values a state view exposes. All of them
// are scalars or value structs, so copying them detaches the view from later
// writes to the live WorldView.
type conditionValues struct {
	playerDetected  bool
	playerPos       maze.Vec2
	lastKnownPos    maze.Vec2
	distanceBand    int
	stunned         bool
	searchExhausted bool
	caught          bool
	playerElement   int
	selfElement     int
	atDisadvantage  bool
	atAdvantage     bool
}

func snapshotConditionValues(w *WorldView) conditionValues {
	return conditionValues{
		playerDetected:  w.PlayerDetected,
		playerPos:       w.PlayerPos,
		lastKnownPos:    w.LastKnownPos,
		distanceBand:    w.DistanceBand,
		stunned:         w.Stunned,
		searchExhausted: w.SearchExhausted,
		caught:          w.Caught,
		playerElement:   w.PlayerElement,
		selfElement:     w.SelfElement,
		atDisadvantage:  w.AtDisadvantage,
		atAdvantage:     w.AtAdvantage,
	}
}

// stateView is one immutable state view over a snapshot of the world view's
// condition-visible values. Action discovery delegates to the live state:
// actions mutate the world in place by design and are not state reads.
type stateView struct {
	state  *State
	values conditionValues
	req    pabt.StateViewRequest
}

// OpenStateView implements pabt.TypedStateViewProvider.
func (p *ViewProvider) OpenStateView(req pabt.StateViewRequest) (pabt.TypedStateView[Condition], error) {
	if p == nil || p.state == nil || p.state.world == nil {
		return nil, fmt.Errorf("brain: nil state for view")
	}
	return &stateView{state: p.state, values: snapshotConditionValues(p.state.world), req: req}, nil
}

func (v *stateView) Variable(key any) (any, error) {
	switch k, ok := key.(VarKey); {
	case !ok:
		return nil, fmt.Errorf("brain: unknown key type %T", key)
	case k == KeyPlayerDetected:
		return v.values.playerDetected, nil
	case k == KeyPlayerPos:
		return v.values.playerPos, nil
	case k == KeyLastKnownPos:
		return v.values.lastKnownPos, nil
	case k == KeyDistanceBand:
		return v.values.distanceBand, nil
	case k == KeyStunned:
		return v.values.stunned, nil
	case k == KeySearchExhausted:
		return v.values.searchExhausted, nil
	case k == KeyCaught:
		return v.values.caught, nil
	case k == KeyPlayerElement:
		return v.values.playerElement, nil
	case k == KeySelfElement:
		return v.values.selfElement, nil
	case k == KeyAtDisadvantage:
		return v.values.atDisadvantage, nil
	case k == KeyAtAdvantage:
		return v.values.atAdvantage, nil
	default:
		return nil, fmt.Errorf("brain: unknown VarKey %v", k)
	}
}

func (v *stateView) Actions(failed Condition) ([]pabt.Action[Condition], error) {
	return v.state.Actions(failed)
}

func (v *stateView) Revision() pabt.StateRevision {
	// Every field is a scalar or value struct, so fmt's default rendering is a
	// complete identity of the snapshot.
	fingerprint := fmt.Sprintf("%+v", v.values)
	return pabt.StateRevision{
		PlanRevision:  v.req.PlanRevision,
		WorldRevision: fingerprint,
	}
}

func (v *stateView) Coherence() pabt.StateCoherence {
	return pabt.CoherenceSnapshot
}

func (v *stateView) Close() error { return nil }

// Observer is a pabt.ExecutionObserver that reads the post-action world view
// values for the action's effects.
type Observer struct {
	state *State
}

func NewObserver(s *State) *Observer { return &Observer{state: s} }

// ObserveExecution implements pabt.ExecutionObserver.
func (o *Observer) ObserveExecution(req pabt.ActionObservationRequest) (pabt.ActionObservation, error) {
	var out pabt.ActionObservation
	for _, eff := range req.Effects {
		k, ok := eff.Key.(VarKey)
		if !ok {
			continue
		}
		view := req.View
		if view == nil {
			view = borrowedConditionView{state: o.state}
		}
		val, err := view.Variable(k)
		obs := pabt.EffectObservation{EffectID: eff.ID, Known: err == nil}
		if err == nil {
			obs.Value = val
		}
		out.EffectValues = append(out.EffectValues, obs)
	}
	return out, nil
}

// Verifier is a pabt.TransitionVerifier that issues preserves/breaks verdicts
// by comparing each effect's declared value against the post-action world view.
type Verifier struct {
	state *State
}

func NewVerifier(s *State) *Verifier { return &Verifier{state: s} }

// VerifyTransitions implements pabt.TransitionVerifier.
func (v *Verifier) VerifyTransitions(req pabt.TransitionRequest) ([]pabt.RelationVerdict, error) {
	var out []pabt.RelationVerdict
	for _, eff := range req.Effects {
		k, ok := eff.Key.(VarKey)
		if !ok {
			continue
		}
		view := req.View
		if view == nil {
			view = borrowedConditionView{state: v.state}
		}
		val, err := view.Variable(k)
		verdict := pabt.RelationVerdict{
			EffectID:        eff.ID,
			PostconditionID: req.PostconditionID,
			Method:          "worldview-compare",
		}
		if err != nil {
			verdict.Result = pabt.RelationUnavailable
			out = append(out, verdict)
			continue
		}
		// Compare the post-action value against the effect's declared value.
		if valuesEqual(val, eff.Value) {
			verdict.Result = pabt.RelationPreserves
		} else {
			verdict.Result = pabt.RelationBreaks
		}
		out = append(out, verdict)
	}
	return out, nil
}

type borrowedConditionView struct {
	state *State
}

func (b borrowedConditionView) Variable(key any) (any, error) { return b.state.Variable(key) }
func (b borrowedConditionView) Revision() pabt.StateRevision  { return pabt.StateRevision{} }
func (b borrowedConditionView) Coherence() pabt.StateCoherence {
	return pabt.CoherenceUnknown
}

func valuesEqual(a, b any) bool {
	switch av := a.(type) {
	case bool:
		if bv, ok := b.(bool); ok {
			return av == bv
		}
	case int:
		if bv, ok := b.(int); ok {
			return av == bv
		}
	case maze.Vec2:
		if bv, ok := b.(maze.Vec2); ok {
			return av == bv
		}
	}
	if a == nil || b == nil {
		return a == b
	}
	// Only compare dynamic types Go allows; an uncomparable value cannot be
	// equal to another value by == and must be reported as unequal instead of
	// panicking out of a tick.
	if !reflect.TypeOf(a).Comparable() || !reflect.TypeOf(b).Comparable() {
		return false
	}
	return a == b
}
