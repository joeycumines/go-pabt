//go:build example

package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/joeycumines/go-pabt/examples/labyrinth/game"
	"github.com/joeycumines/go-pabt/examples/labyrinth/maze"
	"github.com/joeycumines/go-pabt/examples/labyrinth/net/proto"
	"github.com/joeycumines/go-pabt/examples/labyrinth/net/ws"
	"github.com/joeycumines/go-pabt/examples/labyrinth/netcode"
	"github.com/joeycumines/go-pabt/examples/labyrinth/playtest"
	"github.com/joeycumines/go-pabt/examples/labyrinth/world"
)

var (
	sin = math.Sin
	cos = math.Cos
)

//go:embed client
var clientFS embed.FS

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "loopback listen address for the game page")
	seed := flag.Uint64("seed", 0, "maze seed; 0 picks one at random")
	pauseWithoutPlayer := flag.Bool("pause-without-player", true, "freeze the world while no player has entered the game")
	flag.Parse()

	if *seed == 0 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			log.Fatalf("labyrinth: seed: %v", err)
		}
		*seed = binary.LittleEndian.Uint64(b[:])
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Build the maze, world, and game. NewGame registers the tick hook
	// (actor AI, stun timers, damage, win/lose, escalation) on the loop, so
	// all game logic runs on the single-writer goroutine.
	m := maze.Generate(*seed, 21, 21)
	g := game.NewGameWithOptions(m, game.TargetActorCount, *seed, game.Options{ // roster size lives in game.TargetActorCount
		PauseWithoutPlayer: *pauseWithoutPlayer,
	})

	// Start the authoritative loop.
	go g.Loop.Run(ctx)

	// Start the snapshot fan-out at 20Hz.
	encoder := proto.NewEncoder()
	go g.SnapshotFanOut(func(snap *world.Snapshot, ackSeq uint64) ([]byte, error) {
		return encoder.EncodeSnap(snapshotToProto(snap), ackSeq)
	})

	// Periodically garbage-collect sessions that exceeded the rejoin grace period.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				g.CleanupSessions()
			}
		}
	}()

	// HTTP server: static files + WebSocket upgrade.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("labyrinth: listen %s: %v", *addr, err)
	}

	client, err := fs.Sub(clientFS, "client")
	if err != nil {
		log.Fatalf("labyrinth: client embed: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(client)))
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		handleWebSocket(w, r, g)
	})
	mux.HandleFunc("/api/playtest/telemetry", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Get("reset") == "1" {
			g.ResetTelemetry()
		}
		recs := g.TelemetryRecords()
		snap := g.Loop.Snapshot()
		ep := playtest.EpisodeResult{
			Config: playtest.Config{
				Seed:    *seed,
				Persona: playtest.PersonaName(r.URL.Query().Get("persona")),
				Ticks:   len(recs),
				Actors:  game.TargetActorCount,
			},
			Maze:          g.Maze,
			Records:       recs,
			Causality:     playtest.SummarizeCausality(recs),
			PulsesFired:   g.PulsesFired(),
			TeleportsUsed: g.TeleportsUsed(),
		}
		if snap != nil {
			ep.FinalPhase = snap.Phase
			ep.FinalRound = snap.Round
			ep.FinalRunnerHP = snap.Runner.HP
		}
		ep.Oracles = playtest.EvaluateOracles(&ep)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"causality": ep.Causality,
			"oracles":   ep.Oracles,
			"markdown":  playtest.RenderMarkdownReport([]playtest.EpisodeResult{ep}),
			"svg":       playtest.RenderSVGMap(&ep),
			"ticks":     len(recs),
		})
	})

	mux.HandleFunc("/api/playtest/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Get("reset") == "1" {
			g.ResetEvents()
			w.WriteHeader(http.StatusOK)
			return
		}
		q := game.EventQuery{}
		if fromStr := r.URL.Query().Get("from"); fromStr != "" {
			from, err := strconv.Atoi(fromStr)
			if err != nil || from < 0 {
				http.Error(w, "invalid 'from' tick parameter", http.StatusBadRequest)
				return
			}
			q.FromTick = from
			q.HasFrom = true
		}
		if toStr := r.URL.Query().Get("to"); toStr != "" {
			to, err := strconv.Atoi(toStr)
			if err != nil || to < 0 {
				http.Error(w, "invalid 'to' tick parameter", http.StatusBadRequest)
				return
			}
			q.ToTick = to
			q.HasTo = true
		}
		if q.HasFrom && q.HasTo && q.FromTick > q.ToTick {
			http.Error(w, "'from' tick must not exceed 'to' tick", http.StatusBadRequest)
			return
		}
		q.Type = r.URL.Query().Get("type")
		recs := g.QueryEvents(q)
		if recs == nil {
			recs = []game.EventRecord{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"events": recs,
			"count":  len(recs),
		})
	})

	srv := &http.Server{Handler: mux}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("labyrinth: serve: %v", err)
		}
	}()

	log.Printf("GAME  http://%s/  seed %d", ln.Addr(), *seed)

	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("labyrinth: shutdown: %v", err)
	}
	log.Printf("labyrinth: stopped")
}

// handleWebSocket upgrades the connection and manages the WebSocket session.
func handleWebSocket(w http.ResponseWriter, r *http.Request, g *game.Game) {
	// Hijack the HTTP connection to get the raw net.Conn for WebSocket.
	hj, ok := w.(http.Hijacker)
	if !ok {
		log.Printf("ws: response writer does not support hijacking")
		return
	}
	rawConn, buf, err := hj.Hijack()
	if err != nil {
		log.Printf("ws: hijack failed: %v", err)
		return
	}

	// Perform the WebSocket upgrade using the already-parsed request.
	// The HTTP server has already consumed the request bytes, so we
	// validate the parsed request rather than re-reading from the wire.
	br := buf.Reader
	_, err = ws.UpgradeFromRequest(rawConn, br, r)
	if err != nil {
		log.Printf("ws: upgrade failed: %v", err)
		rawConn.Close()
		return
	}
	conn := ws.NewConn(rawConn, br, 32)
	defer conn.Close()

	// Create or rejoin a player session. A reconnecting client presents its
	// prior token as a query parameter; if it matches a retained session the
	// prediction state is preserved instead of resetting to maze start.
	// AddSession returns this connection's generation atomically (no
	// separate lookup that a concurrent rejoin could slip between).
	rejoinToken := r.URL.Query().Get("token")
	sess, token, gen := g.AddSession(rejoinToken)
	// Teardown is deferred until after the channels exist (below).
	var snapCh chan []byte
	var eventCh chan game.Event
	var treeCh chan map[string][]byte
	defer func() { g.ReleaseConnection(sess.ID, gen, snapCh, eventCh, treeCh) }()

	// If the world was in a terminal phase, AddSession queued a reset; wait
	// for it to land so this connection's first snapshot is the fresh game,
	// not a stale terminal phase that the client's terminal-phase fallback
	// would turn into an instant game-over overlay.
	g.WaitForRunningPhase(2 * time.Second)

	// Send session token.
	sessionMsg, _ := proto.EncodeSession(token)
	conn.WriteMessage(ws.OpText, sessionMsg)

	// Send the authoritative maze. The client renders and collides against
	// this grid verbatim, so there is never a client/server maze desync.
	mazeMsg, err := proto.EncodeMaze(g.MazePayload())
	if err != nil {
		log.Printf("ws: encode maze: %v", err)
		rawConn.Close()
		return
	}
	conn.WriteMessage(ws.OpText, mazeMsg)

	// Subscribe to snapshots and events. The generation stamps each
	// registration so a dying connection's late Subscribe can never
	// displace this one (double-reload inversion).
	snapCh = make(chan []byte, 32)
	eventCh = make(chan game.Event, 64)
	treeCh = make(chan map[string][]byte, 4)
	g.Subscribe(sess.ID, gen, snapCh)
	g.SubscribeEvents(sess.ID, gen, eventCh)
	g.SubscribeTrees(sess.ID, gen, treeCh)

	// Writer goroutine: send snapshots, events, and tree frames.
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A write failure must unblock the read loop below: otherwise the
		// handler waits on <-done while the reader waits for another frame,
		// and neither the session nor its subscriptions are released.
		defer func() { conn.Close() }()
		for {
			select {
			case data, ok := <-snapCh:
				if !ok {
					return
				}
				if err := conn.WriteMessage(ws.OpText, data); err != nil {
					return
				}
			case evt, ok := <-eventCh:
				if !ok {
					return
				}
				encoded, err := json.Marshal(evt.Data)
				if err != nil {
					// An unencodable payload (for example a cycle) must not be
					// sent as an empty or partial event. Skip it and keep the
					// connection alive for the next genuine event.
					log.Printf("ws: encode event data: %v", err)
					continue
				}
				data, err := proto.EncodeEvent(proto.Event{
					Type: evt.Type,
					Data: encoded,
				})
				if err != nil {
					continue
				}
				// Write events on the socket directly. They must not be
				// buffered into a side channel that nothing drains, or
				// every gameplay event (clash, stun, hit, death) is lost.
				if err := conn.WriteMessage(ws.OpText, data); err != nil {
					return
				}
			case frames, ok := <-treeCh:
				if !ok {
					return
				}
				for actorID, frameData := range frames {
					data, err := proto.EncodeTree(actorID, frameData)
					if err != nil {
						continue
					}
					if err := conn.WriteMessage(ws.OpText, data); err != nil {
						return
					}
				}
			}
		}
	}()

	// Reader loop: receive inputs and fire events.
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}

		env, err := proto.Decode(msg)
		if err != nil {
			continue
		}

		switch env.Type {
		case "input":
			input, err := proto.DecodeInput(env)
			if err != nil {
				continue
			}
			cmd := netcode.InputCmd{
				Seq:     env.InputSeq,
				Forward: input.Forward,
				Strafe:  input.Strafe,
				Yaw:     input.Yaw,
				Pitch:   input.Pitch,
				Sprint:  input.Sprint,
			}
			g.ApplyInput(sess.ID, cmd)

			if input.Fire {
				// Pulse fire: raycast from the runner's eye position along
				// the aim ray (yaw + pitch), matching the client camera's
				// forward vector. The server resolves the ray against actor
				// history and the maze grid; the client only supplies the
				// aim angles, never a target position.
				snap := g.Loop.Snapshot()
				if snap != nil {
					aim := netcode.RayHitOrigin{
						Pos:   snap.Runner.Pos,
						Yaw:   input.Yaw,
						Pitch: input.Pitch,
					}
					g.FirePulse(sess.ID, snap.Round, aim)
				}
			}
		case "play":
			play, err := proto.DecodePlay(env)
			if err != nil {
				continue
			}
			g.SetPlaying(sess.ID, play.On)
		case "debug":
			dbg, err := proto.DecodeDebug(env)
			if err != nil {
				continue
			}
			g.DebugTeleport(sess.ID, maze.Vec2{X: dbg.X, Y: dbg.Y})
		case "debugcmd":
			dc, err := proto.DecodeDebugCmd(env)
			if err != nil {
				continue
			}
			switch dc.Cmd {
			case "replan":
				g.DebugReplan(dc.Arg)
			case "pause":
				g.DebugPause(dc.Arg)
			case "resume":
				g.DebugResume(dc.Arg)
			case "inject":
				var actorID string
				var x, y float64
				if _, err := fmt.Sscanf(dc.Arg, "%s %f,%f", &actorID, &x, &y); err == nil {
					g.DebugInject(actorID, maze.Vec2{X: x, Y: y})
				}
			}
		}
	}

	<-done
}

func snapshotToProto(snap *world.Snapshot) proto.SnapshotPayload {
	p := proto.SnapshotPayload{
		Round:            snap.Round,
		Phase:            int(snap.Phase),
		Intensity:        snap.Intensity,
		TerritoryControl: snap.TerritoryControl,
		Runner: proto.RunnerState{
			X:        snap.Runner.Pos.X,
			Y:        snap.Runner.Pos.Y,
			Yaw:      snap.Runner.Yaw,
			Pitch:    snap.Runner.Pitch,
			Grounded: snap.Runner.Grounded,
			HP:       snap.Runner.HP,
			Element:  snap.Runner.Element,
		},
	}
	for _, m := range snap.Minotaurs {
		p.Minotaurs = append(p.Minotaurs, proto.MinotaurState{
			ID:       m.ID,
			X:        m.Pos.X,
			Y:        m.Pos.Y,
			Stunned:  m.Stunned,
			Type:     m.Type,
			Element:  m.Element,
			HP:       m.HP,
			Strategy: m.Strategy,
			Atk:      m.Atk,
			AtkType:  m.AtkType,
		})
	}
	for _, b := range snap.Bolts {
		p.Bolts = append(p.Bolts, proto.BoltState{
			ID:      b.ID,
			X:       b.Pos.X,
			Y:       b.Pos.Y,
			VX:      b.Vel.X,
			VY:      b.Vel.Y,
			Element: b.Element,
		})
	}
	for _, h := range snap.Hazards {
		p.Hazards = append(p.Hazards, proto.HazardState{
			X:       h.Pos.X,
			Y:       h.Pos.Y,
			Element: h.Element,
			TTL:     h.TTL,
		})
	}
	for _, pu := range snap.PowerUps {
		p.PowerUps = append(p.PowerUps, proto.PowerUpState{
			X:       pu.Pos.X,
			Y:       pu.Pos.Y,
			Element: pu.Element,
			Active:  pu.Active,
		})
	}
	p.SigilsHeld = snap.SigilsHeld
	p.GateLocked = snap.GateLocked
	for _, s := range snap.Sigils {
		p.Sigils = append(p.Sigils, proto.SigilState{
			X:       s.Pos.X,
			Y:       s.Pos.Y,
			Element: s.Element,
			Taken:   s.Taken,
		})
	}
	return p
}
