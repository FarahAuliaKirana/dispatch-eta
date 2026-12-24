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

var ErrRideNotFound = errors.New("ride not found")

// Ride is the state kept for one assignment: what was predicted when the
// driver was chosen, and (once the driver arrives) what actually happened.
type Ride struct {
	ID             string
	DriverID       string
	RiderID        string
	Status         string // assigned | arrived | completed
	CreatedAt      time.Time
	ArrivedAt      time.Time
	ETASeconds     float64
	ETAP90Seconds  float64 // 0 when the fallback produced the ETA
	ETASource      string
	FallbackReason string
	ModelVersion   string
	Pickup         geo.Point
}

func rideKey(id string) string       { return "ride:" + id }
func driverRideKey(id string) string { return "driver:" + id + ":ride" }
func ms(t time.Time) string          { return strconv.FormatInt(t.UnixMilli(), 10) }
func fromMs(s string) time.Time      { n, _ := strconv.ParseInt(s, 10, 64); return time.UnixMilli(n) }
func f64(s string) float64           { v, _ := strconv.ParseFloat(s, 64); return v }
func fmtF(v float64) string          { return strconv.FormatFloat(v, 'f', -1, 64) }

// claimScript removes the driver from the available set and, only if that
// succeeded, marks the driver busy and writes the ride, all in one atomic step.
// ZREM returns 1 for exactly one caller, so two riders can never share a driver.
var claimScript = redis.NewScript(`
if redis.call('ZREM', KEYS[1], ARGV[1]) == 1 then
  redis.call('SET', KEYS[2], ARGV[2], 'EX', ARGV[3])
  redis.call('HSET', KEYS[3], unpack(ARGV, 4))
  redis.call('EXPIRE', KEYS[3], ARGV[3])
  return 1
end
return 0`)

// Claim assigns ride.DriverID to the ride if the driver is still available.
func (r *Redis) Claim(ctx context.Context, ride Ride) (bool, error) {
	ttl := strconv.Itoa(int(RideTTL.Seconds()))
	args := []any{ride.DriverID, ride.ID, ttl,
		"driver_id", ride.DriverID, "rider_id", ride.RiderID, "status", "assigned",
		"created_ms", ms(ride.CreatedAt), "eta_s", fmtF(ride.ETASeconds), "eta_p90_s", fmtF(ride.ETAP90Seconds),
		"eta_source", ride.ETASource, "fallback_reason", ride.FallbackReason, "model_version", ride.ModelVersion,
		"pickup_lat", fmtF(ride.Pickup.Lat), "pickup_lon", fmtF(ride.Pickup.Lon)}
	n, err := claimScript.Run(ctx, r.rdb, []string{keyAvailable, driverRideKey(ride.DriverID), rideKey(ride.ID)}, args...).Int()
	return n == 1, err
}

// SetPrediction fills in the ETA of a ride that was claimed before it was known.
func (r *Redis) SetPrediction(ctx context.Context, ride Ride) error {
	return r.rdb.HSet(ctx, rideKey(ride.ID),
		"eta_s", fmtF(ride.ETASeconds), "eta_p90_s", fmtF(ride.ETAP90Seconds), "eta_source", ride.ETASource,
		"fallback_reason", ride.FallbackReason, "model_version", ride.ModelVersion).Err()
}

// GetRide reads a ride.
func (r *Redis) GetRide(ctx context.Context, id string) (*Ride, error) {
	h, err := r.rdb.HGetAll(ctx, rideKey(id)).Result()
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
	n, err := arrivedScript.Run(ctx, r.rdb, []string{rideKey(id)}, ms(at)).Int()
	if err != nil {
		return nil, false, err
	}
	if n == -1 {
		return nil, false, ErrRideNotFound
	}
	ride, err = r.GetRide(ctx, id)
	return ride, n == 1, err
}

var completeScript = redis.NewScript(`
local driver = redis.call('HGET', KEYS[1], 'driver_id')
if not driver then return -1 end
if redis.call('HGET', KEYS[1], 'status') == 'completed' then return 0 end
redis.call('HSET', KEYS[1], 'status', 'completed')
redis.call('DEL', 'driver:' .. driver .. ':ride')
redis.call('GEOADD', KEYS[2], ARGV[1], ARGV[2], driver)
redis.call('ZADD', KEYS[3], ARGV[3], driver)
return 1`)

// Complete ends the ride and makes the driver available at the drop-off point.
// Completing twice is a no-op.
func (r *Redis) Complete(ctx context.Context, id string, dropoff geo.Point) error {
	n, err := completeScript.Run(ctx, r.rdb, []string{rideKey(id), keyAvailable, keySeen},
		fmtF(dropoff.Lon), fmtF(dropoff.Lat), r.now().Unix()).Int()
	if err != nil {
		return err
	}
	if n == -1 {
		return ErrRideNotFound
	}
	return nil
}
