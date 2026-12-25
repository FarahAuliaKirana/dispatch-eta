package matching

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/geo"
	"dispatch-eta/matching/internal/metrics"
	"dispatch-eta/matching/internal/store"
)

const (
	// maxBatch closes a batch early, which also keeps riders x candidates
	// below the ETA service's limit of 5,000 pairs.
	maxBatch     = 500
	wideSearch   = 64              // drivers looked up per rider when Candidates is not enough
	roughSpeed   = 4.0             // m/s, only to preselect pairs by distance
	storeWorkers = 16              // concurrent Redis calls per batch
	flushTimeout = 5 * time.Second // upper bound on resolving one batch
)

type answer struct {
	match *Match
	err   error
}

type waiter struct {
	riderID string
	pickup  geo.Point
	asked   time.Time // first request of this rider, retries included
	done    chan answer
}

// batcher collects riders while drivers are scarce and hands them to flush
// together, window after the first one joined.
type batcher struct {
	window time.Duration
	flush  func([]*waiter)

	mu      sync.Mutex
	pending []*waiter
	timer   *time.Timer
	batchNo int // lets a timer that fires late see that its batch is gone
}

// wait joins the current batch and blocks until it is resolved. A rider who
// hangs up before the batch closes is taken out, so no driver is sent to them.
// After that the answer is awaited, because a driver may already be claimed.
func (b *batcher) wait(ctx context.Context, w *waiter) (*Match, error) {
	b.mu.Lock()
	b.pending = append(b.pending, w)
	if len(b.pending) == 1 {
		no := b.batchNo
		b.timer = time.AfterFunc(b.window, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.batchNo == no {
				b.closeLocked()
			}
		})
	}
	if len(b.pending) >= maxBatch {
		b.closeLocked()
	}
	b.mu.Unlock()

	select {
	case a := <-w.done:
		return a.match, a.err
	case <-ctx.Done():
	}
	if b.leave(w) {
		return nil, ctx.Err()
	}
	a := <-w.done
	return a.match, a.err
}

func (b *batcher) closeLocked() {
	b.timer.Stop()
	b.batchNo++
	if ws := b.pending; len(ws) > 0 {
		b.pending = nil
		go b.flush(ws)
	}
}

// leave reports whether w was still waiting and has been removed.
func (b *batcher) leave(w *waiter) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := slices.Index(b.pending, w)
	if i < 0 {
		return false
	}
	b.pending = slices.Delete(b.pending, i, i+1)
	if len(b.pending) == 0 {
		b.closeLocked()
	}
	return true
}

// resolve matches all riders of one batch at once: as many riders as possible,
// then the lowest total ETA. Time already waited counts in a rider's favour
// when there are not enough drivers. Every waiter gets exactly one answer.
func (s *Service) resolve(ws []*waiter) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	metrics.BatchRiders.Observe(float64(len(ws)))
	defer func() { metrics.BatchDuration.Observe(time.Since(start).Seconds()) }()

	cands := make([][]store.Candidate, len(ws))
	failed := make([]error, len(ws))
	inParallel(len(ws), func(i int) {
		cands[i], failed[i] = s.store.Nearby(ctx, ws[i].pickup, s.cfg.RadiusKm, s.cfg.Candidates, s.cfg.DriverMaxAge)
	})
	now := s.now()
	s.widen(ctx, ws, cands, now)

	var pairs []eta.Pair
	column := map[string]int{} // driver id -> column of the cost matrix
	for i, cs := range cands {
		for _, c := range cs {
			pairs = append(pairs, eta.Pair{Driver: c.Location, Pickup: ws[i].pickup})
			if _, ok := column[c.DriverID]; !ok {
				column[c.DriverID] = len(column)
			}
		}
	}
	type option struct {
		cand store.Candidate
		eta  eta.PairETA
	}
	options := make([]map[int]option, len(ws)) // rider -> column -> option
	cost := make([][]float64, len(ws))
	var etas []eta.PairETA
	if len(pairs) > 0 {
		etas = s.eta.EstimatePairs(ctx, pairs)
	}
	n := 0
	for i, cs := range cands {
		options[i] = make(map[int]option, len(cs))
		cost[i] = slices.Repeat([]float64{noPair}, len(column))
		for _, c := range cs {
			j := column[c.DriverID]
			options[i][j] = option{c, etas[n]}
			cost[i][j] = etas[n].Seconds - now.Sub(ws[i].asked).Seconds()
			n++
		}
	}
	assigned := assignMinCost(cost)
	batchID := newID()
	busy := make([]bool, len(column)) // columns whose driver got a rider
	var left []geo.Point
	for i, j := range assigned {
		if j < 0 {
			left = append(left, ws[i].pickup)
		} else {
			busy[j] = true
		}
	}
	s.demand.batchLeft(left, now)

	inParallel(len(ws), func(i int) {
		w := ws[i]
		if failed[i] != nil {
			metrics.Matches.WithLabelValues("error").Inc()
			w.done <- answer{err: failed[i]}
			return
		}
		if assigned[i] < 0 {
			metrics.Matches.WithLabelValues("no_driver").Inc()
			w.done <- answer{err: ErrNoDriver}
			return
		}
		o := options[i][assigned[i]]
		ride := store.Ride{ID: newID(), DriverID: o.cand.DriverID, RiderID: w.riderID, CreatedAt: s.now(),
			ETASeconds: o.eta.Seconds, ETAP90Seconds: o.eta.P90Seconds, ETASource: o.eta.Source,
			FallbackReason: o.eta.FallbackReason, ModelVersion: o.eta.ModelVersion, Pickup: w.pickup}
		ok, err := s.store.Claim(ctx, ride)
		switch {
		case err != nil:
			w.done <- answer{err: claimFailed(err)}
		case !ok: // taken since the search by a rider outside this batch
			metrics.Matches.WithLabelValues("lost_race").Inc()
			w.done <- answer{err: ErrNoDriver}
		default:
			if o.eta.FallbackReason != "" {
				metrics.ETAFallbacks.WithLabelValues(o.eta.FallbackReason).Inc()
			}
			log := make([]considered, len(cands[i]))
			for k, c := range cands[i] {
				j, outcome := column[c.DriverID], passed
				if j == assigned[i] {
					outcome = chosen
				} else if busy[j] {
					outcome = otherRide
				}
				log[k] = consider(c, options[i][j].eta.Seconds, outcome)
			}
			s.decided(ride.ID, batchID, log)
			m := s.matched(ride.ID, o.cand, o.eta, len(cands[i]))
			m.Batched = true
			w.done <- answer{match: m}
		}
	})
}

// widen makes sure that free drivers are not left out of a batch. Riders around
// one spot all find the same few nearest drivers, so with more riders than
// drivers found, others stay idle although somebody could use them. Riders whose
// search was full look further, everyone is matched by distance, and the driver
// a rider gets that way joins the rider's nearest ones. That adds at most one
// pair per rider to the ETA call.
func (s *Service) widen(ctx context.Context, ws []*waiter, cands [][]store.Candidate, now time.Time) {
	found := map[string]bool{}
	full := false
	for _, cs := range cands {
		full = full || len(cs) >= s.cfg.Candidates
		for _, c := range cs {
			found[c.DriverID] = true
		}
	}
	if !full || len(found) >= len(ws) {
		return
	}
	wide := make([][]store.Candidate, len(ws))
	inParallel(len(ws), func(i int) {
		wide[i] = cands[i]
		if len(cands[i]) < s.cfg.Candidates {
			return
		}
		if cs, err := s.store.Nearby(ctx, ws[i].pickup, s.cfg.RadiusKm, wideSearch, s.cfg.DriverMaxAge); err == nil {
			wide[i] = cs
		}
	})
	column := map[string]int{}
	for _, cs := range wide {
		for _, c := range cs {
			if _, ok := column[c.DriverID]; !ok {
				column[c.DriverID] = len(column)
			}
		}
	}
	cost := make([][]float64, len(ws))
	pick := make([]map[int]store.Candidate, len(ws))
	for i, cs := range wide {
		cost[i] = slices.Repeat([]float64{noPair}, len(column))
		pick[i] = make(map[int]store.Candidate, len(cs))
		for _, c := range cs {
			j := column[c.DriverID]
			cost[i][j] = c.DistanceKm*1000/roughSpeed - now.Sub(ws[i].asked).Seconds()
			pick[i][j] = c
		}
	}
	for i, j := range assignMinCost(cost) {
		if j < 0 {
			continue
		}
		c := pick[i][j]
		if !slices.ContainsFunc(cands[i], func(o store.Candidate) bool { return o.DriverID == c.DriverID }) {
			cands[i] = append(cands[i], c)
		}
	}
}

func inParallel(n int, f func(i int)) {
	var wg sync.WaitGroup
	var next atomic.Int64
	for range min(n, storeWorkers) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				f(i)
			}
		})
	}
	wg.Wait()
}
