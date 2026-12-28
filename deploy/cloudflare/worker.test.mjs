// Run with: node --test deploy/cloudflare/worker.test.mjs
import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { test } from "node:test";

registerHooks({
  resolve: (name, context, next) =>
    name === "cloudflare:workers"
      ? { url: "data:text/javascript,export class DurableObject { constructor(ctx, env) { this.ctx = ctx; this.env = env; } }", shortCircuit: true }
      : next(name, context),
});
const { default: worker, Encoder } = await import("./worker.js");

const JOB = "0123456789abcdef0123456789abcdef";

// setup returns a Worker environment whose containers behave as `monitor` says.
function setup(monitor) {
  const started = [];
  const objects = new Map();
  const env = {
    ENCODE_TOKEN: "secret",
    ENCODER_ENV: '{"SOURCE_BUCKET":"src"}',
    INSTANCE: '{"vcpu":4,"memoryMib":12288,"diskMb":20000}',
    ENCODER: {
      getByName(name) {
        if (!objects.has(name)) {
          const container = {
            running: false,
            images: { encoder: "registry/encoder@sha256:1" },
            start(options) { this.running = true; started.push(options); },
            monitor,
            async setInactivityTimeout(ms) { assert.ok(ms > 0 && ms <= 21_600_000); },
          };
          objects.set(name, new Encoder({ container, waitUntil() {} }, env));
        }
        return objects.get(name);
      },
    },
  };
  const call = (body, { token = "secret", method = "POST", path = "/encode" } = {}) =>
    worker.fetch(new Request(`https://encoder.example.test${path}`, {
      method, headers: { Authorization: `Bearer ${token}` }, body: method === "POST" ? JSON.stringify(body) : undefined,
    }), env);
  return { env, call, started };
}

test("starts one container per job with the encoder's settings", async () => {
  const { call, started } = setup(async () => {});
  assert.equal((await call({ pair: "my app", job: JOB })).status, 202);
  assert.equal((await call({ pair: "my app", job: JOB })).status, 202);
  assert.equal(started.length, 1);
  assert.deepEqual(started[0].env, { SOURCE_BUCKET: "src", ENCODE_PAIR: "my app", ENCODE_JOB: JOB });
  assert.equal(started[0].instance.vcpu, 4);
  assert.equal(started[0].enableInternet, true);
});

test("reports an encoder that stops at once, so the host takes over", async () => {
  const { call } = setup(async () => { throw new Error("exit code 1"); });
  assert.equal((await call({ pair: "p", job: JOB })).status, 502);
});

test("refuses everything else", async () => {
  const { env, call, started } = setup(async () => {});
  assert.equal((await call({ pair: "p", job: JOB }, { token: "wrong" })).status, 401);
  assert.equal((await call({ pair: "p", job: "../../x" })).status, 400);
  assert.equal((await call({ job: JOB })).status, 400);
  assert.equal((await call(null)).status, 400);
  assert.equal((await call({}, { method: "GET" })).status, 404);
  assert.equal((await call({}, { path: "/" })).status, 404);
  env.ENCODE_TOKEN = undefined;
  assert.equal((await call({ pair: "p", job: JOB }, { token: "undefined" })).status, 401);
  assert.equal(started.length, 0);
});
