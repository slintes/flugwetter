# Flugwetter ✈️

Aviation weather dashboard for a configurable list of NW-German airfields, built around one
question: **can I fly from this airfield in the next few days?**

A Go backend fetches and scores forecast data; a vanilla-JS frontend draws four synchronised
charts with real aviation symbols — wind barbs, cloud symbols, weather icons.

## The charts

All four share one time axis and pan and zoom together.

| Chart | Shows |
|---|---|
| **VFR rating** | A five-band rating per hour — perfect, good, difficult, critical or no-go — with a weather icon. The headline. |
| **Clouds** | Cloud layers by height with coverage and cloud base as a flight level. |
| **Wind** | Wind barbs by altitude, plus 10m speed, gusts and the crosswind component. |
| **Temperature** | Temperature, dew point, and precipitation with probability-scaled bars. |

**Visibility is not forecast or included in the VFR rating.** Fog and poor visibility can
make an otherwise favourable rating unsafe. Check current observations and aviation forecasts
before flying. DWD discontinued the ICON visibility parameter in its open data.

Each factor — cloud base, total wind, crosswind, precipitation, heat and
daylight — is judged on its own curve: perfect, good, difficult, critical, or past a hard
limit into no-go. The hour's rating is simply the worst band any single factor reaches, a
weakest-link read rather than a sum, so one critical crosswind rates exactly as badly as it
would alongside three merely-good factors. An unscored hour (no daylight window resolved)
is rendered as "no data", not as bad weather.

A gust reading well past what the rest of the hour is doing — wind gusts or crosswind gusts
alone, judged on their own absolute value — does not affect the rating at all, but earns a
small warning mark on the badge: a nudge to check, not a reason to fail an otherwise good
hour.

Every limit lives in one table, `vfrLimits` in `internal/server/vfr.go`. Hovering an hour on
the VFR chart lists every factor that is not perfect, worst first, and what it rated.

All four charts shade the light behind the data: grey for night, bounded by civil twilight —
the same boundary that rates those hours no-go, so the shading and the rating always agree —
and a lighter grey for the civil twilight either side of it, the hours that are legal but
rate difficult for it. At the home airfield a green band marks its published operating hours,
0800–1800Z, which is 10:00–20:00 local in summer and 09:00–19:00 in winter. Every other
airfield's operating times are shown as text under the picker, copied verbatim from the AIP
with the page it came from and a link to the airfield's own site.

At the home airfield the charts also shade the hours ED-R 37A — the restricted area EDWN
sits inside — is active, in red, between night and green in precedence. The times come from
the DFS airspace use plan, which the map picker also draws: every area with published
activity is shown in red, and clicking one lists its times and limits. Only areas reaching
below 8000 ft are asked for — higher ones are none of this dashboard's business — and three
weeks of them, so the map answers questions the seven-day forecast cannot. The plan is
complete only for the first few days and thins out after that, covers activations below
FL100, and is explicitly not the authoritative source — AIP ENR 5.1 and NOTAM are.

Crosswind is computed against **true** runway headings taken from OpenStreetMap geometry
rather than the published magnetic designators, and a multi-runway field is scored on its
best runway.

## Running it

```bash
make dev            # frontend served from disk: edit CSS/JS and reload
go run .            # frontend served from the embedded copy
make test           # Go and frontend suites
make hooks          # install the pre-commit hook (recommended, once)
```

Then <http://localhost:8080>.

The binary is self-contained — the frontend, the airport list and the timezone database are
all compiled in — so it runs from any directory.

### Configuration

| Variable | Effect |
|---|---|
| `OPENAIP_API_KEY` | Enables the openAIP airspace overlay on the map picker. Without it the map falls back to OpenStreetMap alone. |
| `FLUGWETTER_AIRPORTS_FILE` | Replaces the built-in airport list. |
| `FLUGWETTER_LOG_LEVEL` | `debug` \| `info` \| `warn` \| `error`. `debug` traces every VFR scoring decision. |
| `FLUGWETTER_DEV` | Serve the frontend from disk instead of the embedded copy. |

## Layout

```
main.go                     entrypoint; -healthcheck probes a running instance
internal/server/            HTTP surface, weather processing, caches, VFR scoring
internal/web/               embeds and serves the frontend
internal/web/frontend/      the assets: index.html, styles.css, js/, icons/, vendor/
internal/web/jstest/        frontend tests, kept out of the embedded tree
```

`internal/web` is a separate package because a `go:embed` pattern cannot leave its own
package directory, so the assets have to live under whichever package embeds them. The JS
tests sit outside `frontend/` for the same reason: that directory is embedded wholesale.

## Data sources

- **[Open-Meteo](https://open-meteo.com/)** — hourly forecast, `icon_seamless`, 18 pressure
  levels. Cached per airport; the backend polls tracked model metadata every 5 minutes and
  schedules a refresh for 10 minutes after a new run becomes available, allowing time for
  Open-Meteo's servers to synchronize. ICON-D2 RUC updates hourly, ICON-D2 and ICON-EU every
  3 hours, and ICON global every 6. The browser checks RUC availability every 5 minutes
  and falls back to a timer if it is unavailable. The displayed run time is the newest
  tracked initialization, not provenance for every value in the blended forecast; other
  contributing datasets are not yet tracked. When run detection fails the page warns, and
  when Open-Meteo is unreachable an expired cached forecast is flagged `stale`.
- **[sunrise-sunset.org](https://sunrise-sunset.org/)** — daylight and civil twilight, one
  lookup per date.
- **[OpenStreetMap](https://www.openstreetmap.org/)** and optionally
  **[openAIP](https://www.openaip.net/)** — map picker tiles. openAIP is proxied so the API
  key never reaches the browser.

Browser libraries are vendored rather than loaded from a CDN, so the dashboard itself makes
no third-party requests at all.

## Deployment

```bash
make build          # OCI image, tagged :<commit> and :latest
make push
make restart        # replays the pod on the server
make deploy         # all three, in order
```

The image is `scratch` plus a CA bundle: two files, ~10MB, running as uid 65532.
`/api/config` reports the commit it was built from, so what is deployed can be checked
rather than inferred from a tag that always says `latest`. Rolling back is re-tagging an
older commit as `latest`.

The healthcheck is attached at run time rather than baked into the image — an image
`HEALTHCHECK` is a Docker-schema field with no OCI equivalent, and podman drops it:

```bash
podman run --health-cmd '["/flugwetter","-healthcheck"]' ...
```

JSON array form matters. A bare string is run through `/bin/sh`, which a `scratch` image
does not have, so every probe would fail while the server ran perfectly.

## Documentation

- **`CLAUDE.md`** — architecture and the non-obvious constraints that are easy to break.
  Worth reading before changing the charts.
- **`design-airport-selection.md`** — why airport selection works the way it does.
- **`internal/web/frontend/vendor/README.md`** — vendored library versions and how to update.

## Licence

MIT — see `LICENSE`. Weather icons are Visual Crossing's 2nd Set (Color), LGPL; see
`internal/web/frontend/icons/LICENSE`.
