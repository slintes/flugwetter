// The forecast reload decision and fetch-time label.
//
// The frontend watches the server's cache generation, not an individual model run.
//
// Deliberately free of the DOM and of Chart.js, so internal/web/jstest/ can run it under
// node --test -- the same rule viewport.js, barbs.js and time.js follow.

// Go encodes a zero time.Time as this, which is what /api/status reports before any
// metadata poll has succeeded. It is a value, not an absence, so it has to be recognised
// explicitly or "unknown" reads as "a run from the year 1".
const ZERO_TIME = '0001-01-01T00:00:00Z';

export function isKnownRun(run) {
    return typeof run === 'string' && run !== '' && run !== ZERO_TIME;
}

// Refresh on a new cache generation, and periodically even if status is unavailable.
export function shouldReload(renderedRevision, latestRevision, ageMs, maxAgeMs) {
    if (Number.isSafeInteger(renderedRevision) && Number.isSafeInteger(latestRevision)
        && renderedRevision !== latestRevision) {
        return true;
    }
    // Also retry periodically when status is unavailable or the forecast is stale.
    return ageMs >= maxAgeMs;
}

// A fetch time identifies the payload's age, not the age or provenance of its models.
export function formatForecastTime(value) {
    if (!isKnownRun(value)) return '';
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return '';
    return `Forecast fetched ${date.toLocaleString()}`;
}

// shouldReloadPage decides whether the page itself is out of date -- a deployment happened
// and this tab is running frontend code the server no longer serves.
//
// The forecast reload above cannot cover this: a deployment does not change the model run,
// so a tab left open across one keeps its old JS indefinitely. That is harmless while the
// wire format holds and breaks the page the moment a field is renamed.
//
// Both commits must be known and differ. An unstamped build reports "unknown" on both sides,
// which compares equal and reloads nothing -- right, because a developer running `go run .`
// is the one case where reloading the page under them is pure nuisance.
export function shouldReloadPage(loadedCommit, servedCommit) {
    if (!loadedCommit || !servedCommit) {
        return false;
    }
    return loadedCommit !== servedCommit;
}
