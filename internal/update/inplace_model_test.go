package update

import (
	"fmt"
	"testing"
)

// The exhaustive model of the in-place updater (design §3.3), run against the real Next and ExecTarget.
// One updater runs at most (systemd's one unit). Every action Next returns is one atomic step; between
// any two steps the environment may kill the updater, crash or stop the Mate, restart the container,
// start and end a person's turn, let a drain expire, or write a foreign binary. Every state and
// transition is checked against the invariants, then fair liveness on the fault-free graph: no
// non-quiescent dead end, and no strongly connected set of states that a fair run could stay in.

type mVer uint8

const (
	vNone mVer = iota
	vG         // last-good at the start
	vC         // the release offered
	vX         // a binary written by hand
)

var verName = [...]string{"", "g", "c", "x"}

type mQual uint8

const (
	qGood  mQual = iota
	qLoops       // the supervisor exits at once
	qFails       // serves, but the judge's check fails
	qHangs       // never answers, never exits
)

type mMate uint8

const (
	mDown mMate = iota
	mServing
	mLooping
	mRestarting
	mHanging
	mMigrating
)

type mShape uint8

const (
	shOld mShape = iota
	shNew
)

type mRec struct {
	Phase     Phase
	To        mVer
	DrainBoot int8
	Boot      int8
}

type mState struct {
	Bin, LastGood, Failed                                 mVer
	Rec                                                   mRec
	BootDone, CBoot                                       int8
	M                                                     mMate
	MBoot                                                 int8
	Loaded                                                mVer
	Adm, AdmJ, Turn                                       bool
	Run                                                   bool
	Mem                                                   Memory
	DB                                                    mShape
	Snap, PW                                              bool
	Q                                                     mQual
	Crash, MCrash, CRestart, Turns, Expiry, Foreign, Stop int8
	// Z: the candidate is zcp, which the updater reloads under the running server; otherwise it is
	// the Mate, which exits and starts again (and migrates the database it serves).
	Z bool
}

// mutation names one construction the checker must find broken when it is removed.
type mutation string

func (s *mState) record() Record {
	r := Record{Phase: s.Rec.Phase, What: WhatMate, To: verName[s.Rec.To], Failed: verName[s.Failed]}
	if s.Z {
		r.What = WhatZCP
	}
	if s.Rec.DrainBoot >= 0 {
		r.DrainBootID = fmt.Sprint("m", s.Rec.DrainBoot)
	}
	if s.Rec.Boot > 0 {
		r.Boot = fmt.Sprint("b", s.Rec.Boot)
	}
	return r
}

func (s *mState) qual(v mVer) mQual {
	switch v {
	case vC:
		return s.Q
	case vX:
		return qLoops
	case vNone, vG:
	}
	return qGood
}

func (s *mState) exe(mu mutation) mVer {
	boot := fmt.Sprint("b", s.CBoot)
	if mu == "noscope" {
		boot = s.record().Boot
	}
	if r := s.record(); ExecTarget(r, r.What, boot, verName[s.LastGood]) == "c" {
		return vC
	}
	return s.LastGood
}

func (s *mState) facts(mu mutation) Facts {
	f := Facts{
		Boot: fmt.Sprint("b", s.CBoot), BinIsLastGood: s.Bin == s.LastGood || mu == "noputback",
		LastGood: verName[s.LastGood], Offer: "c", MateBoot: fmt.Sprint("m", s.MBoot), MateRuns: verName[s.Loaded],
		Healthy: s.qual(s.Loaded) == qGood,
	}
	switch s.M {
	case mDown:
		if s.BootDone == s.CBoot && mu != "nostart" {
			f.Mate = MateStopped
		}
	case mServing:
		f.Mate = MateServing
	case mLooping:
		f.Mate = MateLooping
	case mHanging:
		if mu != "noclock" {
			f.Mate, f.DeadlineGone = MateHanging, true
		}
	case mRestarting, mMigrating:
	}
	return f
}

func (s *mState) allowedLoad(mu mutation) string {
	v := s.exe(mu)
	if s.Failed != vNone && v == s.Failed {
		return "INV3 a version marked failed was started again"
	}
	if s.BootDone != s.CBoot && v != s.LastGood {
		return "INV4 a container boot starts the Mate on a binary other than last-good"
	}
	return ""
}

// load is systemd starting zerops@mate; the Mate migrates its database when the candidate starts.
func (s *mState) load(mu mutation) string {
	s.Loaded = s.exe(mu)
	s.Turn, s.Adm, s.AdmJ = false, false, false
	if s.Z { // a zcp candidate starts the Mate's last-good server: the database keeps its shape
		s.serve()
		return ""
	}
	if s.Loaded == vC && s.LastGood != vC && s.DB != shNew {
		s.M = mMigrating
		return ""
	}
	if s.Loaded != vC && s.DB != shOld {
		if !s.Snap {
			s.M = mLooping // the older Mate refuses the newer database
			return ""
		}
		if s.PW {
			return "M4 a restore drops a person's work done while the candidate was judged"
		}
		s.DB = shOld
	}
	s.serve()
	return ""
}

func (s *mState) serve() {
	switch s.qual(s.Loaded) {
	case qLoops:
		s.M = mLooping
		return
	case qHangs:
		s.M = mHanging
		return
	case qGood, qFails:
	}
	s.M = mServing
	s.MBoot++
	if s.Loaded == vC && s.LastGood != vC {
		s.Adm, s.AdmJ = true, true // ZCP_UPDATE_CANDIDATE: admission closed until the commit's cancel
	}
}

// step performs the action Next chooses; ok is false when Next waits for the environment.
func (s mState) step(mu mutation) (mState, bool, string) {
	mem := s.Mem
	if mu == "staledrain" {
		mem.Drained = true // a drain of an earlier run taken for this run's own
	}
	switch Next(s.record(), s.facts(mu), mem) {
	case ActDone:
		s.Run = false
	case ActWait:
		return s, false, ""
	case ActStartMate:
		bad := s.allowedLoad(mu)
		if v := s.load(mu); bad == "" {
			bad = v
		}
		return s, true, bad
	case ActPutBack, ActInstall:
		s.Bin = s.LastGood
	case ActOffer:
		if s.Failed == vC {
			return s, true, "INV3 the updater offers a version marked failed"
		}
		s.Rec = mRec{Phase: PhaseDraining, To: vC, DrainBoot: -1}
	case ActDrain:
		if s.M != mServing {
			return s, true, "the updater asked a Mate that does not serve to drain"
		}
		if s.Turn && !s.Adm || mu == "livelock" {
			if s.Rec.Phase == PhaseDraining {
				s.Rec = mRec{Phase: PhaseIdle, DrainBoot: -1}
			}
			s.Run = false
			break
		}
		s.Adm = true
		s.Rec.DrainBoot = s.MBoot
		s.Mem.ExitRefused, s.Mem.Exited, s.Mem.Drained, s.Mem.Reloaded = false, false, true, false
	case ActJudge:
		s.Rec.Phase, s.Rec.Boot = PhaseJudging, s.CBoot
	case ActExit:
		if (s.Adm || mu == "nofence") && s.MBoot == s.Rec.DrainBoot {
			if s.Turn {
				return s, true, "INV1 the fenced exit cut a running turn"
			}
			s.M, s.Adm, s.AdmJ = mRestarting, false, false
			s.Mem.Exited = true
		} else {
			s.Mem.ExitRefused = true
		}
	case ActReload:
		if s.M != mServing {
			return s, true, "the updater reloaded a Mate that does not serve"
		}
		s.Mem.Reloaded = true
		v := s.exe(mu)
		if v == s.Loaded {
			break // the supervisor already runs the zcp the exec rule names
		}
		bad := s.allowedLoad(mu)
		s.Loaded = v
		if s.qual(v) == qLoops { // the new supervisor exits at once: systemd restarts the unit, server and all
			if s.Turn {
				return s, true, "INV1 a reload into a crashing zcp cut a running turn"
			}
			s.M, s.Adm, s.AdmJ = mRestarting, false, false
		}
		return s, true, bad
	case ActRestartMate:
		s.M, s.Turn, s.Adm, s.AdmJ = mRestarting, false, false, false
	case ActLink:
		if s.M != mServing || s.Loaded != vC || s.qual(vC) != qGood {
			return s, true, "INV5 last-good set to a version no judge passed"
		}
		s.LastGood, s.PW = vC, false
	case ActOpen:
		s.Adm, s.AdmJ = false, false // the cancel ends a drain's hold as it opens a candidate
		s.Snap = false
		s.Mem.Opened = true
	case ActClear:
		s.Rec = mRec{Phase: PhaseIdle, DrainBoot: -1}
		if s.AdmJ {
			s.Snap = false
		}
		s.Adm, s.AdmJ = false, false // its cue, a cancel, ends a drain's hold and opens a candidate
	case ActRollBack:
		s.Rec = mRec{Phase: PhaseRollingBack, To: vC, DrainBoot: s.Rec.DrainBoot, Boot: s.Rec.Boot}
		s.Failed = vC
		s.Mem.Reloaded = false
	}
	return s, true, ""
}

type mEdge struct {
	to   mState
	bad  string
	kind uint8 // 1 updater, 2 turn end, 3 systemd start, 4 unit start, 5 migration, 9 fault
}

func (s mState) succ(mu mutation, faults bool) []mEdge {
	var out []mEdge
	var kind uint8
	add := func(t mState, bad string) { out = append(out, mEdge{t, bad, kind}) }
	if s.Run {
		kind = 1
		if t, ok, bad := s.step(mu); ok {
			add(t, bad)
		}
		kind = 9
		if faults && s.Crash > 0 {
			t := s
			t.Run, t.Mem = false, Memory{}
			t.Crash--
			add(t, "")
		}
	}
	kind = 2
	if s.Turn {
		t := s
		t.Turn = false
		add(t, "")
	}
	kind = 3
	if s.M == mDown && s.BootDone != s.CBoot { // initCommands start zerops@mate
		t := s
		bad := t.allowedLoad(mu)
		if v := t.load(mu); bad == "" {
			bad = v
		}
		t.BootDone = t.CBoot
		add(t, bad)
	}
	if s.M == mRestarting || (s.M == mLooping && s.Loaded != s.exe(mu)) {
		t := s
		bad := t.allowedLoad(mu)
		if v := t.load(mu); bad == "" {
			bad = v
		}
		add(t, bad)
	}
	kind = 5
	if s.M == mMigrating { // the Mate snapshots its database, then migrates it in one transaction
		t := s
		if !t.Snap {
			t.Snap = true
		} else {
			t.DB = shNew
			t.serve()
		}
		add(t, "")
	}
	kind = 4
	if !s.Run && (!s.quiescent() || faults) {
		t := s
		t.Run, t.Mem = true, Memory{} // the timer, a request, boot: all start the one unit
		add(t, "")
	}
	if !faults {
		return out
	}
	kind = 9
	if (s.M == mServing || s.M == mLooping || s.M == mHanging || s.M == mMigrating) && s.Stop > 0 && s.BootDone == s.CBoot {
		t := s
		t.M, t.Turn, t.Adm, t.AdmJ = mDown, false, false, false
		t.Stop--
		add(t, "")
	}
	if s.M == mServing && !s.Adm && !s.Turn && s.Turns > 0 {
		t := s
		t.Turn = true
		t.Turns--
		if t.DB == shOld {
			t.Snap = false // last-good writes: an older snapshot no longer equals the database
		} else if t.LastGood != vC {
			t.PW = true
		}
		add(t, "")
	}
	// A drain's hold lapses only past its deadline (10 minutes), never within the run that took it.
	if s.Adm && !s.AdmJ && s.Expiry > 0 && (!s.Run || !s.Mem.Drained) {
		t := s
		t.Adm = false
		t.Expiry--
		add(t, "")
	}
	if (s.M == mServing || s.M == mHanging || s.M == mMigrating) && s.MCrash > 0 {
		t := s
		t.M, t.Turn, t.Adm, t.AdmJ = mRestarting, false, false, false
		t.MCrash--
		add(t, "")
	}
	if s.CRestart > 0 {
		t := s
		t.Run, t.Mem, t.M, t.Turn, t.Adm, t.AdmJ, t.Loaded = false, Memory{}, mDown, false, false, false, vNone
		t.CBoot++
		t.CRestart--
		add(t, "")
	}
	if s.Foreign > 0 {
		t := s
		t.Bin = vX
		t.Foreign--
		add(t, "")
	}
	return out
}

func (s mState) stateBad() string {
	switch {
	case s.Failed != vNone && s.Bin == s.Failed:
		return "INV3 /usr/local/bin holds a version marked failed"
	case s.Z:
	case s.M == mServing && s.Loaded != vC && s.DB != shOld:
		return "M1 an older Mate serves on the candidate's shape"
	case s.M == mServing && s.Loaded == vC && s.DB != shNew:
		return "M1 the candidate serves on an unmigrated shape"
	}
	return ""
}

func (s mState) quiescent() bool {
	return !s.Run && s.Rec.Phase == PhaseIdle && s.Bin == s.LastGood && s.M == mServing && s.Loaded == s.LastGood &&
		!s.Adm && (s.LastGood == vC || s.Failed == vC)
}

// explore returns the first violation found, or "" when every invariant and fair liveness hold.
func explore(mu mutation, q mQual, z bool) (string, int) {
	init := mState{Z: z, Bin: vG, LastGood: vG, Rec: mRec{Phase: PhaseIdle, DrainBoot: -1}, CBoot: 1, BootDone: 1, M: mServing,
		MBoot: 1, Loaded: vG, Q: q, Crash: 2, MCrash: 2, CRestart: 2, Turns: 2, Expiry: 1, Foreign: 1, Stop: 1}
	seen := map[mState]bool{init: true}
	queue := []mState{init}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if bad := s.stateBad(); bad != "" {
			return bad, len(seen)
		}
		for _, e := range s.succ(mu, true) {
			if e.bad != "" {
				return e.bad, len(seen)
			}
			if !seen[e.to] {
				seen[e.to] = true
				queue = append(queue, e.to)
			}
		}
	}
	return fairLiveness(mu, seen), len(seen)
}

func fairLiveness(mu mutation, reach map[mState]bool) string {
	index := map[mState]int32{}
	low := map[mState]int32{}
	onStack := map[mState]bool{}
	var stack []mState
	var next int32
	type frame struct {
		s     mState
		edges []mEdge
		i     int
	}
	succs := func(s mState) []mEdge {
		if s.quiescent() {
			return nil
		}
		return s.succ(mu, false)
	}
	for root := range reach {
		if _, ok := index[root]; ok {
			continue
		}
		work := []frame{{s: root, edges: succs(root)}}
		index[root], low[root] = next, next
		next++
		stack = append(stack, root)
		onStack[root] = true
		for len(work) > 0 {
			f := &work[len(work)-1]
			if f.i == 0 && len(f.edges) == 0 && !f.s.quiescent() {
				return fmt.Sprintf("liveness: dead end %+v", f.s)
			}
			if f.i < len(f.edges) {
				e := f.edges[f.i]
				f.i++
				if e.bad != "" {
					return e.bad
				}
				if _, ok := index[e.to]; !ok {
					index[e.to], low[e.to] = next, next
					next++
					stack = append(stack, e.to)
					onStack[e.to] = true
					work = append(work, frame{s: e.to, edges: succs(e.to)})
				} else if onStack[e.to] && index[e.to] < low[f.s] {
					low[f.s] = index[e.to]
				}
				continue
			}
			s := f.s
			work = work[:len(work)-1]
			if len(work) > 0 {
				p := work[len(work)-1].s
				if low[s] < low[p] {
					low[p] = low[s]
				}
			}
			if low[s] != index[s] {
				continue
			}
			var comp []mState
			for {
				t := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[t] = false
				comp = append(comp, t)
				if t == s {
					break
				}
			}
			if bad := fairCycle(mu, comp); bad != "" {
				return bad
			}
		}
	}
	return ""
}

// fairCycle reports a strongly connected set a fair run can stay in forever: cyclic, not quiescent, and
// with no event enabled in all its states that is never taken inside it.
func fairCycle(mu mutation, comp []mState) string {
	in := map[mState]bool{}
	for _, s := range comp {
		in[s] = true
	}
	cyclic := len(comp) > 1
	enabledAll, taken := ^uint16(0), uint16(0)
	for _, s := range comp {
		if s.quiescent() {
			return ""
		}
		var enabled uint16
		for _, e := range s.succ(mu, false) {
			enabled |= 1 << e.kind
			if in[e.to] {
				taken |= 1 << e.kind
				cyclic = cyclic || e.to == s
			}
		}
		enabledAll &= enabled
	}
	if !cyclic || enabledAll&^taken != 0 {
		return ""
	}
	return fmt.Sprintf("liveness: a fair cycle of %d states never reaches quiescence, e.g. %+v", len(comp), comp[0])
}

// witness: internal/update/inplace.go | if r.Phase == PhaseJudging && r.What == what && r.Boot == boot && r.To != "" && r.To != lastGood && r.To != r.Failed { → if r.Phase == PhaseJudging && r.What == what && r.To != "" && r.To != lastGood && r.To != r.Failed {
func TestInplace_IPModel_EveryInterleavingHolds(t *testing.T) {
	t.Parallel()
	quals := map[mQual]string{qGood: "good", qLoops: "loops", qFails: "fails", qHangs: "hangs"}
	parts := map[bool]string{false: "mate", true: "zcp"}
	for z, part := range parts {
		for q, name := range quals {
			t.Run(part+" "+name, func(t *testing.T) {
				t.Parallel()
				if bad, n := explore("", q, z); bad != "" {
					t.Fatalf("%s candidate %s, %d states: %s", part, name, n, bad)
				}
			})
		}
	}
	// Each construction is load-bearing: removing it makes the checker find a violation, in the
	// smallest model that shows it (the zcp candidate's is about half the Mate's); the mutants of
	// liveness explore that whole model.
	mutants := []struct {
		mu mutation
		z  bool
		q  mQual
	}{
		{"noscope", false, qGood},
		{"nostart", true, qFails},
		{"noputback", true, qLoops},
		{"noclock", true, qHangs},
		{"nofence", false, qGood},
		{"livelock", false, qGood},
		{"staledrain", true, qLoops},
	}
	for _, m := range mutants {
		t.Run(string(m.mu), func(t *testing.T) {
			t.Parallel()
			if bad, _ := explore(m.mu, m.q, m.z); bad == "" {
				t.Fatalf("mutant %s: every invariant still held for the %s candidate %s", m.mu, parts[m.z], quals[m.q])
			}
		})
	}
}
