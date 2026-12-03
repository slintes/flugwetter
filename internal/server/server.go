// Package server is the whole application: the HTTP surface, the Open-Meteo and
// sunrise-sunset clients, the caches and the VFR scoring.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"flugwetter/internal/web"
)

// ProcessedWeatherData represents the data structure sent to the frontend
type ProcessedWeatherData struct {
	TemperatureData []TemperaturePoint `json:"temperature_data"`
	CloudData       []CloudPoint       `json:"cloud_data"`
	WindData        []WindPoint        `json:"wind_data"`
	VfrData         []VfrPoint         `json:"vfr_data"`
	// GeneratedAt is when this payload was built from an upstream response. It doubles as
	// the cache entry's timestamp, so the two can never disagree.
	GeneratedAt time.Time `json:"generated_at"`
	// ForecastRevision changes whenever a successful scheduled refresh invalidates caches.
	ForecastRevision uint64 `json:"forecast_revision"`
	// Stale is true when upstream was unreachable and an expired cache entry was served
	// instead. The frontend must say so: silently presenting old weather as current is the
	// one failure a flight-planning tool cannot afford.
	Stale bool `json:"stale"`
	// ModelRuns is the most recently observed metadata for the tracked models at processing
	// time. It is a summary, not guaranteed provenance for each value in the blended forecast.
	ModelRuns []ModelRun `json:"model_runs,omitempty"`
	// NightPeriods are the stretches the charts shade grey, bounded by civil twilight --
	// the same boundary the VFR score zeroes an hour against, so the two cannot disagree.
	NightPeriods []Interval `json:"night_periods,omitempty"`
	// TwilightPeriods are the civil-twilight stretches either side of the day: sunset to
	// civil dusk, civil dawn to sunrise. The same boundaries the score charges the daylight
	// penalty for, drawn a lighter grey than the night they lead into.
	TwilightPeriods []Interval `json:"twilight_periods,omitempty"`
}

// Interval is a half-open stretch of time [From, To).
type Interval struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// RestrictedArea is one ED-R or ED-D with activity planned in the window that was queried.
// Areas with no planned activity are absent, so presence means "has known active times".
type RestrictedArea struct {
	Name    string              `json:"name"` // "ED-R37A"
	Windows []RestrictionWindow `json:"windows"`
	// Polygon is the boundary as [latitude, longitude] pairs, for the map. Absent when the
	// plan gave no geometry, which the map treats as "nothing to draw" rather than an error.
	Polygon [][2]float64 `json:"polygon,omitempty"`
}

// RestrictionWindow is one activation. Lower and Upper are the plan's own notation --
// "GND", "A050", "F100" — passed through rather than converted, for the same reason the
// airfield opening hours are.
type RestrictionWindow struct {
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	Lower string    `json:"lower,omitempty"`
	Upper string    `json:"upper,omitempty"`
}

// RestrictionsResponse is what /api/restrictions serves.
type RestrictionsResponse struct {
	Areas     []RestrictedArea `json:"areas"`
	FetchedAt time.Time        `json:"fetched_at"`
	// Degraded reports that the plan could not be fetched for two consecutive polls, so
	// what is shown is the last known set. Surfaced rather than logged: an airspace plan
	// silently frozen is worse than one visibly old.
	Degraded bool `json:"degraded"`
}

// weatherBrowserCache is how long a browser may reuse a forecast payload without asking.
// Model runs are hours apart, so this only ever collapses an accidental double-fetch.
const weatherBrowserCache = time.Minute

// ModelRun is one weather model's most recent run, as reported by Open-Meteo's per-model
// metadata document.
type ModelRun struct {
	Model string `json:"model"` // "icon_d2"
	// InitializedAt is the model's reference time -- the hour its observations describe.
	InitializedAt time.Time `json:"initialized_at"`
	// AvailableAt is when that run reached the API, typically an hour or more after it was
	// initialized. This is what the poller compares.
	AvailableAt time.Time `json:"available_at"`
}

type TemperaturePoint struct {
	Time                     string  `json:"time"`
	Temperature              float64 `json:"temperature"`
	DewPoint                 float64 `json:"dew_point"`
	Precipitation            float64 `json:"precipitation"`
	PrecipitationProbability *int    `json:"precipitation_probability"`
}

type CloudPoint struct {
	Time        string       `json:"time"`
	CloudLayers []CloudLayer `json:"cloud_layers"`
	Visibility  *float64     `json:"visibility"`
	Base        *int         `json:"base"`
}

type CloudLayer struct {
	HeightFeet int `json:"height_feet"`
	Coverage   int `json:"coverage"`
}

type WindPoint struct {
	Time              string      `json:"time"`
	WindSpeed10m      float64     `json:"wind_speed_10m"`
	WindGusts10m      float64     `json:"wind_gusts_10m"`
	Crosswind10m      float64     `json:"crosswind_10m"`
	CrosswindGusts10m float64     `json:"crosswind_gusts_10m"`
	WindLayers        []WindLayer `json:"wind_layers"`
}

type WindLayer struct {
	HeightFeet int     `json:"height_feet"`
	Speed      float64 `json:"speed"`
	Direction  int     `json:"direction"`
	// No barb-type field here: the frontend's drawWindBarb decides calm-versus-barb from
	// Speed itself. A server-side copy of that decision was carried on every layer of
	// every hour and never read, leaving two 3kt thresholds of which only the JS one had
	// any effect.
}

type VfrPoint struct {
	Time string `json:"time"`
	// Rating is the worst severity any factor in vfrLimits reached this hour --
	// "perfect" unless something drags it down. Empty means the hour could not be scored
	// at all (no daylight window resolved), which the frontend renders as "no data"
	// rather than a rating.
	Rating      string `json:"rating"`
	WeatherCode string `json:"weather_code"`
	// VisibilityKnown is false when the model had no visibility for this hour. Rating is
	// then computed from the remaining factors and the frontend marks it as an estimate.
	VisibilityKnown bool `json:"visibility_known"`
	// Factors explains the rating: one entry per factor that scored worse than perfect,
	// worst first. An hour with nothing against it carries none, so a clear forecast adds
	// nothing to the payload. Every factor that reached the worst band is included, even
	// when that band is no-go -- two factors can be past their wall in the same hour, and
	// both are the reason.
	Factors []VfrFactor `json:"factors,omitempty"`
	// GustWarning flags an hour whose raw gust reading is worth a second look, independent
	// of Rating -- see gustWarning in weather.go for the thresholds. Nil when neither
	// reading crossed its own line.
	GustWarning *VfrGustWarning `json:"gust_warning,omitempty"`
}

// VfrFactor is one factor's contribution to an hour's rating, as scored against vfrLimits.
type VfrFactor struct {
	Factor   string  `json:"factor"`   // "crosswind"
	Value    float64 `json:"value"`    // 7.27
	Unit     string  `json:"unit"`     // "kn"
	Severity string  `json:"severity"` // "good" | "difficult" | "critical" | "no-go"
	// Scale is present when the factor's value was discounted by a second quantity --
	// precipitation is judged on what would fall, times how likely it is to fall. Value
	// above is the raw amount, unscaled; this is what discounted it before Severity was
	// read off the curve.
	Scale *VfrScale `json:"scale,omitempty"`
}

// VfrScale is the quantity that modulated a factor's value.
type VfrScale struct {
	Name  string  `json:"name"`  // "probability"
	Value float64 `json:"value"` // 88
	Unit  string  `json:"unit"`  // "%"
}

// VfrGustWarning carries the raw readings that tripped the gust warning -- not scored, but
// worth naming in the tooltip.
type VfrGustWarning struct {
	WindGusts      float64 `json:"wind_gusts"`
	CrosswindGusts float64 `json:"crosswind_gusts"`
}

// responseWriter is a custom ResponseWriter that captures the status code
type responseWriter struct {
	http.ResponseWriter
	statusCode int
	// written is set on the first WriteHeader or Write, whichever comes first -- a plain
	// Write with no explicit WriteHeader still commits a 200 and a body. The panic
	// recovery in loggingMiddleware uses it to decide whether an error response can still
	// be sent, or whether the handler already started one.
	written bool
}

// WriteHeader captures the status code and calls the underlying ResponseWriter's WriteHeader
func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.written = true
	rw.ResponseWriter.WriteHeader(code)
}

// Write marks the response as started before delegating, for the same reason WriteHeader
// does -- a handler that never calls WriteHeader explicitly still commits the response on
// its first Write.
func (rw *responseWriter) Write(b []byte) (int, error) {
	rw.written = true
	return rw.ResponseWriter.Write(b)
}

// loggingMiddleware logs information about each incoming request and its response status,
// and recovers a panic in the handler chain rather than letting it take the process down.
//
// net/http's own server already recovers per-connection, but it logs through the "log"
// package rather than slog, so a panic was invisible in this server's structured output --
// and it closes the connection with no response at all. Recovering here, inside the
// logging middleware rather than as a separate outer layer, means the request line above is
// always on record even when the handler panics, and a 500 is at least a real response --
// except when gzipMiddleware's own deferred flush already committed an (empty) 200 during
// the panic unwind, which happens first because it sits deeper in the call stack; the panic
// is still logged either way, and the request never crashes the process.
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Log the request
		// No client address at info: this line is written for every request and read
		// routinely (see the deploy skill), and behind nginx it would only ever be the
		// proxy's own address anyway. clientIP -- which honours FLUGWETTER_TRUSTED_PROXY,
		// see ratelimit.go -- goes on the debug-level response line instead, where it is
		// available for troubleshooting without being in the default log stream.
		slog.Info("request", "method", r.Method, "path", r.URL.Path)

		// Create a custom response writer to capture the status code
		rw := &responseWriter{
			ResponseWriter: w,
			statusCode:     http.StatusOK, // Default to 200 OK
		}

		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					slog.Error("panic handling request",
						"method", r.Method, "path", r.URL.Path, "panic", recovered)
					if !rw.written {
						http.Error(rw, "Internal Server Error", http.StatusInternalServerError)
					}
				}
			}()
			next.ServeHTTP(rw, r)
		}()

		// Log the response status
		slog.Debug("response", "status", rw.statusCode, "method", r.Method, "path", r.URL.Path, "from", clientIP(r))
	})
}

// Server timeouts. The zero-value http.Server has none, which is gosec G114: a client can
// hold a connection open indefinitely without ever completing a request. nginx in front
// mitigates it in the current deployment, but the app should not depend on that.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	// Generous relative to the others: a cold airport waits on Open-Meteo, which the shared
	// client caps at 10s, and the response still has to be written after that.
	writeTimeout = 30 * time.Second
	idleTimeout  = 60 * time.Second
	// How long in-flight requests get to finish once a shutdown signal arrives.
	shutdownGrace = 10 * time.Second
)

// Run starts the server and blocks until a shutdown signal arrives. It returns an error
// rather than exiting, so main owns the process lifecycle.
func Run() error {
	setupLogging()

	build := buildInfo()
	slog.Info("flugwetter starting", "commit", build.Commit, "built", build.BuildTime, "go", build.GoVersion)

	// A broken airport list is fatal: an empty one renders as a working UI with no data.
	if err := loadAirports(); err != nil {
		return fmt.Errorf("failed to load airports: %w", err)
	}

	// Signal-driven shutdown, so `make restart` drains in-flight requests rather than
	// cutting them mid-response.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()

	// Evict idle per-IP rate limiters so that map does not grow for the life of the
	// process -- see ratelimit.go.
	go apiLimiters.janitor(ctx)
	go tileLimiters.janitor(ctx)

	// Learn the current model runs before warming, so the first payload carries them and
	// the poller has a baseline to compare against rather than treating every model as new
	// on its first tick.
	modelRuns.poll(ctx)

	// The airspace plan, on its own six-hour cadence. Polled once here so the first page
	// load has it, then left to its ticker -- nothing downstream needs invalidating, so it
	// simply replaces what it holds.
	restrictions.poll(ctx)
	go watchRestrictions(ctx)

	// pre cache weather data for the default airport only. Warming all of them would fire
	// one very large Open-Meteo request per airfield before the first user arrives.
	_, _ = GetWeatherData(ctx, defaultAirport)
	go watchModelRuns(ctx)

	// Serve static files from the embedded frontend (or from disk under FLUGWETTER_DEV).
	assets, err := web.New()
	if err != nil {
		return fmt.Errorf("failed to load frontend assets: %w", err)
	}
	mux.Handle("GET /static/", assets.StaticHandler())

	// API endpoints
	mux.HandleFunc("GET /api/config", getConfig)
	mux.HandleFunc("GET /api/weather", getWeatherData)
	mux.HandleFunc("GET /api/status", getStatus)
	mux.HandleFunc("GET /api/restrictions", getRestrictions)
	if openAIPEnabled() {
		mux.HandleFunc(tileRoute, serveOpenAIPTile)
		slog.Info("openAIP overlay enabled")
	} else {
		slog.Info("openAIP overlay disabled", "hint", "set "+openAIPKeyEnv+" to enable it")
	}
	// "GET /{$}" matches only the root path; a bare "GET /" would also catch every
	// unmatched URL, which gorilla's exact-match router did not do.
	mux.Handle("GET /{$}", indexHandler(assets))

	srv := &http.Server{
		Addr:              ":8080",
		Handler:           loggingMiddleware(rateLimit(securityHeaders(gzipMiddleware(mux)))),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("server starting", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// Either a signal arrives or the listener fails outright; the second case must not
	// leave the process sitting here forever waiting for a signal that will never come.
	select {
	case err := <-serverErr:
		return fmt.Errorf("server failed: %w", err)
	case <-ctx.Done():
	}
	stop() // restore default signal handling, so a second Ctrl-C kills immediately

	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}
	return nil
}

// ConfigResponse is everything the frontend needs to boot: which airfields exist, which one
// to show first, and whether the openAIP overlay is available.
type ConfigResponse struct {
	Airports       []Airport `json:"airports"`
	DefaultAirport string    `json:"default_airport"`
	OpenAIPOverlay bool      `json:"openaip_overlay"`
	// Build identifies the running binary, so a deployment can be checked against what was
	// pushed without guessing from the image tag.
	Build BuildInfo `json:"build"`
}

func getConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// The airport list only changes when the server restarts, but a stale one would offer
	// airfields the backend would then reject, so this is deliberately short.
	w.Header().Set("Cache-Control", "private, max-age=60")

	config := ConfigResponse{
		Airports:       airports,
		DefaultAirport: defaultAirport.Identifier,
		OpenAIPOverlay: openAIPEnabled(),
		Build:          buildInfo(),
	}

	if err := json.NewEncoder(w).Encode(config); err != nil {
		slog.Error("failed to encode config", "error", err)
		http.Error(w, "Failed to encode config", http.StatusInternalServerError)
	}
}

// StatusResponse is what the frontend polls between forecasts. It exists so a client can
// ask "is there anything new" for ~130 bytes instead of re-fetching 63KB of forecast.
type StatusResponse struct {
	// LatestInitializedAt summarizes the newest tracked model initialization time.
	LatestInitializedAt time.Time `json:"latest_initialized_at"`
	// RucAvailableAt is zero when the latest RUC metadata poll failed. It reports
	// tracked ICON metadata, not necessarily the provenance of the best_match forecast.
	RucAvailableAt time.Time `json:"ruc_available_at"`
	// GeneratedAt is when the default airport's cached payload was built.
	GeneratedAt time.Time `json:"generated_at"`
	// ForecastRevision identifies the current cache generation across all airports.
	ForecastRevision uint64 `json:"forecast_revision"`
	// ModelRunsDegraded reports that run detection has stopped working, so refreshes have
	// fallen back to periodic refreshes. Surfaced in the page rather than only logged.
	ModelRunsDegraded bool `json:"model_runs_degraded"`
	// Commit is the running binary's, so an already-open page can notice it is running
	// frontend code this server no longer serves. /api/config carries the full BuildInfo
	// but is read once at load; this endpoint is the one that gets asked again.
	Commit string `json:"commit"`
}

func getStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// Polled every few minutes and the answer changes on its own schedule, so caching it
	// would defeat the point of asking.
	w.Header().Set("Cache-Control", "no-store")

	_, degraded := modelRuns.snapshot()
	cache.mutex.RLock()
	revision := cache.epoch
	cache.mutex.RUnlock()
	status := StatusResponse{
		ForecastRevision:  revision,
		RucAvailableAt:    modelRuns.rucAvailability(),
		ModelRunsDegraded: degraded,
		Commit:            buildInfo().Commit,
	}
	if entry, ok := cachedEntry(defaultAirport.Identifier); ok {
		status.GeneratedAt = entry.data.GeneratedAt
		for _, run := range entry.data.ModelRuns {
			if run.InitializedAt.After(status.LatestInitializedAt) {
				status.LatestInitializedAt = run.InitializedAt
			}
		}
	}

	if err := json.NewEncoder(w).Encode(status); err != nil {
		slog.Error("failed to encode status", "error", err)
	}
}

func getRestrictions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// The plan is refetched every six hours, so a browser holding it for a few minutes
	// costs nothing and saves re-sending the polygons, which are most of the payload.
	w.Header().Set("Cache-Control", "private, max-age=300")

	areas, fetchedAt, degraded := restrictions.snapshot()
	if areas == nil {
		// Encode an empty array rather than null: the frontend iterates it.
		areas = []RestrictedArea{}
	}

	response := RestrictionsResponse{Areas: areas, FetchedAt: fetchedAt, Degraded: degraded}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Error("failed to encode restrictions", "error", err)
	}
}

func getWeatherData(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// An unknown identifier is rejected rather than falling back to the default: serving
	// another airfield's weather under the wrong name is not something the user can spot.
	airport, err := lookupAirport(r.URL.Query().Get("airport"))
	if err != nil {
		slog.Warn("rejected unknown airport", "error", err)
		http.Error(w, "Unknown airport", http.StatusBadRequest)
		return
	}

	data, err := GetWeatherData(r.Context(), airport)
	if err != nil {
		slog.Error("failed to fetch weather data", "airport", airport.Identifier, "error", redactedError(err))
		http.Error(w, "Failed to fetch weather data", http.StatusInternalServerError)
		return
	}

	// Tell the browser this payload is good for a short window only -- long enough to
	// absorb a double-fetch, far short of the backstop TTL.
	//
	// It deliberately does not track cacheDuration any more. The frontend now requests this
	// only when /api/status says the model runs advanced, and serving it from the browser
	// cache at that moment would hand back the forecast from the *previous* run: the one
	// request that must not be answered from cache is the one made because the data
	// changed. Stale data stays uncacheable for the same reason it always did.
	if data.Stale {
		w.Header().Set("Cache-Control", "no-store")
	} else if remaining := weatherBrowserCache - time.Since(data.GeneratedAt); remaining > 0 {
		w.Header().Set("Cache-Control", fmt.Sprintf("private, max-age=%d", int(remaining.Seconds())))
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("failed to encode weather data", "error", err)
		http.Error(w, "Failed to encode weather data", http.StatusInternalServerError)
		return
	}
}
