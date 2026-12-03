import assert from 'node:assert/strict';
import test from 'node:test';

import { shouldReload, shouldReloadPage, isKnownRun, formatForecastTime } from '../frontend/js/status.js';

const MAX_AGE = 15 * 60 * 1000;

test('unchanged cache generation remains until the periodic retry', () => {
    assert.equal(shouldReload(0, 0, 0, MAX_AGE), false);
    assert.equal(shouldReload(7, 7, MAX_AGE, MAX_AGE), true);
});

test('any successful scheduled refresh changes the generation, independent of model runs', () => {
    assert.equal(shouldReload(7, 8, 0, MAX_AGE), true);
    assert.equal(shouldReload(7, 0, 0, MAX_AGE), true); // server restart
});

test('unknown generation or failed status polls fall back to the clock', () => {
    for (const unknown of [null, undefined, '', '0001-01-01T00:00:00Z']) {
        assert.equal(shouldReload(7, unknown, 0, MAX_AGE), false);
        assert.equal(shouldReload(7, unknown, MAX_AGE, MAX_AGE), true);
        assert.equal(shouldReload(unknown, 7, MAX_AGE, MAX_AGE), true);
    }
});

test('forecast label reports fetch time, never claims a model run', () => {
    const value = '2026-08-07T06:00:00Z';
    assert.equal(formatForecastTime(value), `Forecast fetched ${new Date(value).toLocaleString()}`);
    for (const value of [null, '', '0001-01-01T00:00:00Z', 'not-a-date']) {
        assert.equal(formatForecastTime(value), '');
    }
    assert.equal(isKnownRun('0001-01-01T00:00:00Z'), false);
});

test('a different known build reloads the page', () => {
    assert.equal(shouldReloadPage('601c20f', '7a337e0'), true);
    assert.equal(shouldReloadPage('601c20f', '601c20f'), false);
    assert.equal(shouldReloadPage('', '7a337e0'), false);
    assert.equal(shouldReloadPage('601c20f', null), false);
});
