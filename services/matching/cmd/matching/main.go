package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the fallback speed is per NYC local hour; alpine has no zoneinfo

	"github.com/redis/go-redis/v9"

	"dispatch-eta/matching/internal/api"
	"dispatch-eta/matching/internal/eta"
	"dispatch-eta/matching/internal/matching"
	"dispatch-eta/matching/internal/rooms"
	"dispatch-eta/matching/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	rdb := redis.NewClient(&redis.Options{
		Addr:     env("REDIS_ADDR", "localhost:6379"),
		PoolSize: envInt("REDIS_POOL_SIZE", 64),
	})
	drivers := store.NewRedis(rdb)

	estimator := eta.NewEstimator(eta.NewClient(env("ETA_URL", "http://localhost:8000")), eta.Config{
		Timeout:             envDuration("ETA_TIMEOUT", 150*time.Millisecond),
		PairsTimeout:        envDuration("ETA_BATCH_TIMEOUT", time.Second),
		FallbackSpeedKmh:    envFloat("FALLBACK_SPEED_KMH", 14.49),
		FallbackSpeedByHour: envFloats("FALLBACK_SPEED_BY_HOUR"),
		MinSeconds:          60,
		BreakerWindow:       envInt("BREAKER_WINDOW", 20),
		BreakerRatio:        envFloat("BREAKER_RATIO", 0.5),
		BreakerCooldown:     envDuration("BREAKER_COOLDOWN", 2*time.Second),
	}, log)

	cfg := matching.Config{
		RadiusKm:     envFloat("SEARCH_RADIUS_KM", 5),
		Candidates:   envInt("CANDIDATES", 8),
		DriverMaxAge: envDuration("DRIVER_MAX_AGE", 30*time.Second),
		BatchWindow:  envDuration("BATCH_WINDOW", 5*time.Second),
	}
	city := func(s *store.Redis) *api.Server {
		return api.New(s, matching.NewService(s, estimator, cfg, log), s, log)
	}
	handler := city(drivers).Handler()
	if n := envInt("DEMO_ROOMS", 0); n > 0 { // the map demo gives every visitor a city of their own
		handler = rooms.New(n, handler, func(id string) rooms.Room {
			s := drivers.Room(id)
			return rooms.Room{Handler: city(s).Handler(), Drivers: s, Close: func() { _ = s.Clear(context.Background()) }}
		})
	}

	srv := &http.Server{
		Addr:              ":" + env("PORT", "8080"),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		log.Info("listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server_failed", "error", err.Error())
			os.Exit(1)
		}
	}()
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	_ = rdb.Close()
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil {
		return v
	}
	return def
}

// envFloats parses a comma-separated list; anything malformed yields nil.
func envFloats(key string) []float64 {
	raw := os.Getenv(key)
	if raw == "" {
		return nil
	}
	var out []float64
	for _, part := range strings.Split(raw, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return nil
		}
		out = append(out, v)
	}
	return out
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil {
		return v
	}
	return def
}
