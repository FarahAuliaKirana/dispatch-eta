package store

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"dispatch-eta/matching/internal/geo"
)

// RideTTL bounds how long ride state lives; a ride that never completes
// releases its driver when the marker expires.
const RideTTL = 3 * time.Hour

// Ride states. A ride starts assigned; a driver's rejection makes it searching
// until it is assigned again or no driver is left.
const (
	StatusAssigned  = "assigned"
	StatusArrived   = "arrived"
	StatusCompleted = "completed"
	StatusSearching = "searching"
	StatusNoDriver  = "no_driver"
	StatusCancelled = "cancelled"
)

var (
	ErrRideNotFound = errors.New("ride not found")
	// ErrRideState means the ride exists but its state does not allow the call.
	ErrRideState = errors.New("ride state does not allow this")
)

// Ride is the state kept for one assignment: what was predicted when the
// driver was chosen, and (once the driver arrives) what actually happened.
type Ride struct {
	ID             string
	DriverID       string
	RiderID        string
	Status         string    // one of the Status constants
	CreatedAt      time.Time // when the current driver was assigned
	ArrivedAt      time.Time
	ETASeconds     float64
	ETAP90Seconds  float64 // 0 when the fallback produced the ETA
	ETASource      string
	FallbackReason string
	ModelVersion   string
	Pickup         geo.Point
	Trip           *Trip // nil when the rider named no destination
}

// Trip is the drive from the pickup to the rider's destination and what was
// predicted for it. It does not depend on the driver, so it outlives a rejection.
type Trip struct {
	Dropoff       geo.Point
	ETASeconds    float64
	ETAP90Seconds float64 // 0 when unknown
	ETASource     string
}

func (r *Redis) rideKey(id string) string       { return r.prefix + "ride:" + id }
func (r *Redis) rejectedKey(id string) string   { return r.prefix + "ride:" + id + ":rejected" }
func (r *Redis) driverRideKey(id string) string { return r.prefix + "driver:" + id + ":ride" }

func ms(t time.Time) string     { return strconv.FormatInt(t.UnixMilli(), 10) }
func fromMs(s string) time.Time { n, _ := strconv.ParseInt(s, 10, 64); return time.UnixMilli(n) }
func f64(s string) float64      { v, _ := strconv.ParseFloat(s, 64); return v }
func fmtF(v float64) string     { return strconv.FormatFloat(v, 'f', -1, 64) }

// claimScript removes the driver from the available set and, only if that
// succeeded, marks the driver busy and writes the ride, all in one atomic step.
// ZREM returns 1 for exactly one caller, so two riders can never share a driver.
// An existing ride may only get a driver while it is searching for a new one;
// the check stops a rematch from assigning a driver to a ride that was
// cancelled in the meantime.
var claimScript = redis.NewScript(`
local status = redis.call('HGET', KEYS[3], 'status')
if status and status ~= 'searching' then return -1 end
if redis.call('ZREM', KEYS[1], ARGV[1]) == 1 then
  redis.call('SET', KEYS[2], ARGV[2], 'EX', ARGV[3])
  redis.call('HSET', KEYS[3], unpack(ARGV, 4))
  redis.call('EXPIRE', KEYS[3], ARGV[3])
  return 1
end
return 0`)

// Claim assigns ride.DriverID to the ride if the driver is still available.
// It returns ErrRideState if the ride no longer needs a driver.
func (r *Redis) Claim(ctx context.Context, ride Ride) (bool, error) {
	ttl := strconv.Itoa(int(RideTTL.Seconds()))
	args := []any{ride.DriverID, ride.ID, ttl,
		"driver_id", ride.DriverID, "rider_id", ride.RiderID, "status", StatusAssigned,
		"created_ms", ms(ride.CreatedAt), "eta_s", fmtF(ride.ETASeconds), "eta_p90_s", fmtF(ride.ETAP90Seconds),
		"eta_source", ride.ETASource, "fallback_reason", ride.FallbackReason, "model_version", ride.ModelVersion,
		"pickup_lat", fmtF(ride.Pickup.Lat), "pickup_lon", fmtF(ride.Pickup.Lon)}
	n, err := claimScript.Run(ctx, r.rdb, []string{r.prefix + keyAvailable, r.driverRideKey(ride.DriverID), r.rideKey(ride.ID)}, args...).Int()
	if err == nil && n == -1 {
		err = ErrRideState
	}
	return n == 1, err
}

// The ride may have moved to another driver since the ETA was requested.
var predictionScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'driver_id') ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], unpack(ARGV, 2))
return 1`)

// SetPrediction fills in the ETA of a ride that was claimed before it was known.
func (r *Redis) SetPrediction(ctx context.Context, ride Ride) error {
	return predictionScript.Run(ctx, r.rdb, []string{r.rideKey(ride.ID)}, ride.DriverID,
		"eta_s", fmtF(ride.ETASeconds), "eta_p90_s", fmtF(ride.ETAP90Seconds), "eta_source", ride.ETASource,
		"fallback_reason", ride.FallbackReason, "model_version", ride.ModelVersion).Err()
}

// SetTrip stores the destination of a ride that was just assigned.
func (r *Redis) SetTrip(ctx context.Context, id string, t Trip) error {
	return r.rdb.HSet(ctx, r.rideKey(id), "dropoff_lat", fmtF(t.Dropoff.Lat), "dropoff_lon", fmtF(t.Dropoff.Lon),
		"trip_eta_s", fmtF(t.ETASeconds), "trip_eta_p90_s", fmtF(t.ETAP90Seconds), "trip_eta_source", t.ETASource).Err()
}

// GetRide reads a ride.
func (r *Redis) GetRide(ctx context.Context, id string) (*Ride, error) {
	h, err := r.rdb.HGetAll(ctx, r.rideKey(id)).Result()
	if err != nil {
		return nil, err
	}
	if len(h) == 0 {
		return nil, ErrRideNotFound
	}
	ride := &Ride{
		ID: id, DriverID: h["driver_id"], RiderID: h["rider_id"], Status: h["status"],
		CreatedAt: fromMs(h["created_ms"]), ETASeconds: f64(h["eta_s"]), ETAP90Seconds: f64(h["eta_p90_s"]),
		ETASource: h["eta_source"], FallbackReason: h["fallback_reason"], ModelVersion: h["model_version"],
		Pickup: geo.Point{Lat: f64(h["pickup_lat"]), Lon: f64(h["pickup_lon"])},
	}
	if v, ok := h["arrived_ms"]; ok {
		ride.ArrivedAt = fromMs(v)
	}
	if v, ok := h["dropoff_lat"]; ok {
		ride.Trip = &Trip{Dropoff: geo.Point{Lat: f64(v), Lon: f64(h["dropoff_lon"])}, ETASeconds: f64(h["trip_eta_s"]),
			ETAP90Seconds: f64(h["trip_eta_p90_s"]), ETASource: h["trip_eta_source"]}
	}
	return ride, nil
}

var arrivedScript = redis.NewScript(`
local status = redis.call('HGET', KEYS[1], 'status')
if not status then return -1 end
if status ~= 'assigned' then return 0 end
redis.call('HSET', KEYS[1], 'status', 'arrived', 'arrived_ms', ARGV[1])
return 1`)

// MarkArrived records the driver reaching the pickup. first is false when the
// ride was already past "assigned" (a retried call), so the caller can avoid
// counting the same outcome twice.
func (r *Redis) MarkArrived(ctx context.Context, id string, at time.Time) (ride *Ride, first bool, err error) {
	n, err := arrivedScript.Run(ctx, r.rdb, []string{r.rideKey(id)}, ms(at)).Int()
	if err != nil {
		return nil, false, err
	}
	if n == -1 {
		return nil, false, ErrRideNotFound
	}
	ride, err = r.GetRide(ctx, id)
	if err == nil && ride.ArrivedAt.IsZero() {
		return nil, false, ErrRideState // cancelled, being rematched, or completed without an arrival
	}
	return ride, n == 1, err
}

// releaseLua frees the driver of a ride, unless the driver has moved on to
// another ride. KEYS[1] is the ride's key, and whatever stands before "ride:<id>"
// in it is the prefix of the room.
const releaseLua = `
local function release(driver, ride)
  local prefix = string.sub(KEYS[1], 1, -string.len(ride) - 6)
  local key = prefix .. 'driver:' .. driver .. ':ride'
  if redis.call('GET', key) == ride then redis.call('DEL', key) end
end
`

var completeScript = redis.NewScript(releaseLua + `
local driver = redis.call('HGET', KEYS[1], 'driver_id')
if not driver then return -1 end
local status = redis.call('HGET', KEYS[1], 'status')
if status == 'completed' then return 0 end
if status ~= 'assigned' and status ~= 'arrived' then return -2 end
redis.call('HSET', KEYS[1], 'status', 'completed')
release(driver, ARGV[4])
redis.call('GEOADD', KEYS[2], ARGV[1], ARGV[2], driver)
redis.call('ZADD', KEYS[3], ARGV[3], driver)
return 1`)

// Complete ends the ride and makes the driver available at the drop-off point.
// Completing twice is a no-op.
func (r *Redis) Complete(ctx context.Context, id string, dropoff geo.Point) error {
	n, err := completeScript.Run(ctx, r.rdb, []string{r.rideKey(id), r.prefix + keyAvailable, r.prefix + keySeen},
		fmtF(dropoff.Lon), fmtF(dropoff.Lat), r.now().Unix(), id).Int()
	switch {
	case err != nil:
		return err
	case n == -1:
		return ErrRideNotFound
	case n == -2:
		return ErrRideState
	}
	return nil
}

// Cancel and reject do not put the driver back in the geo set: the position is
// not tracked during a ride, so the driver's next "available" ping does it.

var cancelScript = redis.NewScript(releaseLua + `
local status = redis.call('HGET', KEYS[1], 'status')
if not status then return 'missing' end
if status == 'cancelled' or status == 'completed' then return status end
redis.call('HSET', KEYS[1], 'status', 'cancelled')
if status == 'assigned' or status == 'arrived' then
  release(redis.call('HGET', KEYS[1], 'driver_id'), ARGV[1])
end
return status`)

// Cancel ends a ride before the trip and frees its driver. It returns the state
// the ride was in; StatusCancelled means a repeated call that changed nothing.
func (r *Redis) Cancel(ctx context.Context, id string) (was string, err error) {
	was, err = cancelScript.Run(ctx, r.rdb, []string{r.rideKey(id)}, id).Text()
	switch {
	case err != nil:
		return "", err
	case was == "missing":
		return "", ErrRideNotFound
	case was == StatusCompleted:
		return was, ErrRideState
	}
	return was, nil
}

// The driver id is checked because a retried rejection may arrive after the
// ride already went to someone else, who must keep it.
var rejectScript = redis.NewScript(releaseLua + `
local status = redis.call('HGET', KEYS[1], 'status')
if not status then return -1 end
if redis.call('SISMEMBER', KEYS[2], ARGV[1]) == 1 then return 0 end
if status ~= 'assigned' or redis.call('HGET', KEYS[1], 'driver_id') ~= ARGV[1] then return -2 end
redis.call('HSET', KEYS[1], 'status', 'searching')
redis.call('SADD', KEYS[2], ARGV[1])
redis.call('EXPIRE', KEYS[2], ARGV[3])
release(ARGV[1], ARGV[2])
return 1`)

// Reject takes the ride away from driverID and leaves it searching. first is
// false when this driver had already rejected it. rejected lists every driver
// who turned this ride down.
func (r *Redis) Reject(ctx context.Context, id, driverID string) (ride *Ride, rejected []string, first bool, err error) {
	n, err := rejectScript.Run(ctx, r.rdb, []string{r.rideKey(id), r.rejectedKey(id)},
		driverID, id, int(RideTTL.Seconds())).Int()
	switch {
	case err != nil:
		return nil, nil, false, err
	case n == -1:
		return nil, nil, false, ErrRideNotFound
	case n == -2:
		return nil, nil, false, ErrRideState
	}
	if rejected, err = r.rdb.SMembers(ctx, r.rejectedKey(id)).Result(); err != nil {
		return nil, nil, false, err
	}
	ride, err = r.GetRide(ctx, id)
	return ride, rejected, n == 1, err
}

var noDriverScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'status') ~= 'searching' then return 0 end
redis.call('HSET', KEYS[1], 'status', 'no_driver')
return 1`)

// MarkNoDriver gives up on a ride that is still searching.
func (r *Redis) MarkNoDriver(ctx context.Context, id string) error {
	return noDriverScript.Run(ctx, r.rdb, []string{r.rideKey(id)}).Err()
}
