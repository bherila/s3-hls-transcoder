// Starts one container per encoding job. The host calls it with
// {"pair","job"} and a bearer token (see docs/CLOUD_ENCODING.md); the
// container is the transcoder image running cmd/cloudencoder, which does all
// the work and stops when the job is done.
import { DurableObject } from "cloudflare:workers";

// The most Cloudflare allows. The encoder stops itself at the job's own limit.
const MAX_LIFE_MS = 6 * 60 * 60 * 1000;
// Settings that are wrong make the encoder exit at once. Waiting a moment for
// that lets the host encode the video now instead of when the job expires.
const START_CHECK_MS = 5_000;

export class Encoder extends DurableObject {
  async encode(pair, job) {
    const { container } = this.ctx;
    if (container.running) return; // the same job, dispatched twice
    container.start({
      image: container.images.encoder,
      instance: JSON.parse(this.env.INSTANCE),
      entrypoint: ["/sbin/tini", "--", "/usr/local/bin/cloudencoder"],
      env: { ...JSON.parse(this.env.ENCODER_ENV), ENCODE_PAIR: pair, ENCODE_JOB: job },
      enableInternet: true,
    });
    const exit = container.monitor();
    this.ctx.waitUntil(exit.catch((error) => console.error("encoder failed", pair, job, String(error))));
    await container.setInactivityTimeout(MAX_LIFE_MS);
    let timer;
    const checked = new Promise((resolve) => (timer = setTimeout(resolve, START_CHECK_MS)));
    await Promise.race([exit, checked]).finally(() => clearTimeout(timer));
  }
}

export default {
  async fetch(request, env) {
    if (request.method !== "POST" || new URL(request.url).pathname !== "/encode") {
      return new Response("not found\n", { status: 404 });
    }
    if (!(await tokenMatches(request.headers.get("Authorization") ?? "", env.ENCODE_TOKEN))) {
      return new Response("unauthorized\n", { status: 401 });
    }
    const { pair, job } = (await request.json().catch(() => null)) ?? {};
    if (typeof pair !== "string" || !pair || !/^[0-9a-f]{32}$/.test(job)) {
      return new Response('expected {"pair":"…","job":"…"}\n', { status: 400 });
    }
    try {
      await env.ENCODER.getByName(job).encode(pair, job);
    } catch (error) {
      console.error("could not start the encoder", pair, job, String(error));
      return new Response("the encoder did not start; see the Worker's logs\n", { status: 502 });
    }
    return new Response("accepted\n", { status: 202 });
  },
};

// Compares digests, so the time taken says nothing about the token.
async function tokenMatches(header, token) {
  if (!token) return false;
  const digest = async (text) => new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text)));
  const [a, b] = await Promise.all([digest(header), digest(`Bearer ${token}`)]);
  return a.reduce((diff, byte, i) => diff | (byte ^ b[i]), 0) === 0;
}
