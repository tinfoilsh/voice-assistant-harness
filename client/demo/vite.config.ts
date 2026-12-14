import { createPublicKey } from "node:crypto";
import { readFileSync } from "node:fs";
import type { IncomingMessage } from "node:http";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import { defineConfig } from "vite";

const here = dirname(fileURLToPath(import.meta.url));
const root = resolve(here, "..");

// In development the page reaches the harness through this server, which
// adds the API key to the request so that the page never holds it. What it
// relays is sealed between the page and the harness.
//
// The key is spent for this server's own page only: a request from another
// site, or one that reached this server under a name that is not this
// machine's, is refused.
const LOCAL_NAMES = ["localhost", "127.0.0.1", "[::1]"];
function fromOwnPage(request: IncomingMessage): boolean {
  const host = request.headers.host ?? "";
  return LOCAL_NAMES.includes(host.replace(/:\d+$/, "")) && request.headers.origin === `http://${host}`;
}
const key = process.env.TINFOIL_API_KEY;
// The session key of a harness that runs outside an enclave, which no
// attestation endorses: its public_key.pem.
const devKeyFile = process.env.VOICE_HARNESS_PUBLIC_KEY;
const devKey = devKeyFile ? createPublicKey(readFileSync(devKeyFile)).export({ type: "spki", format: "der" }).toString("hex") : "";
// Without such a key the page uses an enclave, which it verifies against the
// registry project: Tinfoil's own unless others are named.
const PRODUCTION_ENCLAVE = "voice-harness.tinfoil.containers.tinfoil.dev";
const PRODUCTION_PROJECT = "tinfoil/voice-harness";
const LOCAL_HARNESS = "http://127.0.0.1:8443";
const enclave = devKey ? "" : (process.env.VITE_VOICE_ENCLAVE ?? PRODUCTION_ENCLAVE);
const project = process.env.VITE_VOICE_PROJECT ?? PRODUCTION_PROJECT;
const harness = process.env.VOICE_HARNESS_URL ?? (enclave ? `https://${enclave}` : LOCAL_HARNESS);

export default defineConfig({
  resolve: { alias: { "tinfoil-voice": resolve(root, "src/index.ts") } },
  define: {
    __VOICE_DEV_KEY__: JSON.stringify(devKey),
    __VOICE_ENCLAVE__: JSON.stringify(enclave),
    __VOICE_PROJECT__: JSON.stringify(project),
  },
  server: {
    host: "127.0.0.1",
    proxy: {
      "/v1/voice": {
        target: harness,
        ws: true,
        changeOrigin: true,
        bypass: (request) => (fromOwnPage(request) ? undefined : false),
        configure(proxy) {
          proxy.on("proxyReqWs", (request) => {
            if (key) request.setHeader("Authorization", `Bearer ${key}`);
          });
        },
      },
    },
  },
});
