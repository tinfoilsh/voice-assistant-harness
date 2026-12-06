import { cpSync, mkdirSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import { defineConfig, type Plugin } from "vite";

const here = dirname(fileURLToPath(import.meta.url));
const root = resolve(here, "..");

const RUNTIME = "ort-wasm-simd-threaded.wasm";

/** Serves the speech detector's model and runtime from the page's own origin. */
function detectorAssets(): Plugin {
  return {
    name: "detector-assets",
    buildStart() {
      mkdirSync(resolve(here, "public"), { recursive: true });
      cpSync(resolve(root, "assets/silero_vad.onnx"), resolve(here, "public/silero_vad.onnx"));
      cpSync(resolve(root, "node_modules/onnxruntime-web/dist", RUNTIME), resolve(here, "public", RUNTIME));
    },
  };
}

// In development the page talks to a harness on this machine through this
// server, which adds the API key so that the page never holds it.
const harness = process.env.VOICE_HARNESS_URL ?? "http://127.0.0.1:8443";
const key = process.env.TINFOIL_API_KEY;

export default defineConfig({
  plugins: [detectorAssets()],
  resolve: { alias: { "tinfoil-voice": resolve(root, "src/index.ts") } },
  server: {
    host: "127.0.0.1",
    proxy: {
      "/v1/voice": {
        target: harness,
        configure(proxy) {
          proxy.on("proxyReq", (request) => {
            if (key) request.setHeader("Authorization", `Bearer ${key}`);
          });
        },
      },
    },
  },
});
