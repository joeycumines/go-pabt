// bot-sdk.test.mjs - verifies non-finite input is rejected by the bot SDK.

import test from 'node:test';
import assert from 'node:assert/strict';
import { createBotAPI, newCommand } from '../../client/js/bot-sdk.mjs';

test('moveWorld clamps non-finite scale to a finite command', () => {
    const cmd = newCommand();
    const world = { finished: false };
    const obs = { self: { x: 0, z: 0 }, frame: 0, time: 0 };
    const api = createBotAPI(world, cmd, obs);
    api.moveWorld(1, 0, NaN);
    assert.equal(Number.isFinite(cmd.move.x), true);
    assert.equal(Number.isFinite(cmd.move.z), true);
    assert.equal(cmd.move.x, -1);
});
