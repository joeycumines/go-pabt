//go:build example

package game

import (
	"testing"

	"github.com/joeycumines/go-pabt/examples/labyrinth/maze"
)

func TestEscalationStopsAtRosterCap(t *testing.T) {
	m := maze.Generate(42, 21, 21)
	g := NewGame(m, TargetActorCount, 42)

	// Below the cap an escalation round still adds one actor.
	g.World.Round = 300
	g.tickLogic(g.World)
	if got := len(g.World.Minotaurs); got != TargetActorCount+1 {
		t.Fatalf("roster after first escalation = %d, want %d", got, TargetActorCount+1)
	}

	// Fill to the cap. Respawns hold the roster at TargetActorCount without
	// shrinking it, so escalation must refuse to grow it past the cap.
	for len(g.World.Minotaurs) < TargetActorCount+2 {
		before := len(g.World.Minotaurs)
		g.spawnActor(ActorType(0))
		if len(g.World.Minotaurs) == before {
			t.Fatal("could not fill the roster to the cap")
		}
	}
	g.World.Round = 600
	g.tickLogic(g.World)
	if got := len(g.World.Minotaurs); got > TargetActorCount+2 {
		t.Fatalf("roster exceeded the cap: %d > %d", got, TargetActorCount+2)
	}
}

// TestEscalationSpawnsBrute proves the scheduled escalation spawn itself is a
// brute (type 0). The roster is pre-filled to the escalation cap so ordinary
// respawns cannot mask which faction the escalation added.
func TestEscalationSpawnsBrute(t *testing.T) {
	m := maze.Generate(42, 21, 21)
	g := NewGame(m, 0, 42)
	for len(g.World.Minotaurs) < TargetActorCount+1 {
		g.spawnActor(ActorType(1)) // all swarm; only escalation can add a brute
	}
	before := len(g.World.Minotaurs)
	beforeID := g.nextActorID
	for _, a := range g.World.Minotaurs {
		if a.Type == 0 {
			t.Fatal("fixture unexpectedly contains a brute before escalation")
		}
	}
	g.World.Round = g.escalationRounds[0]
	g.tickLogic(g.World)
	after := g.World.Minotaurs
	if len(after) != before+1 {
		t.Fatalf("roster size = %d, want %d after escalation", len(after), before+1)
	}
	// The actor minted by the escalation has the ID immediately after the
	// pre-existing roster. Respawns cannot produce a type-0 ID here.
	want := actorID(0, beforeID+1)
	if after[len(after)-1].ID != want {
		t.Fatalf("escalation spawned %s, want brute %s", after[len(after)-1].ID, want)
	}
}
