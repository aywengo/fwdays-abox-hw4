#!/usr/bin/env node
// Minimal zero-dependency OpenAI-compatible /v1/embeddings server for local x-ray.
// Produces deterministic L2-normalized 256-dim feature-hashed vectors from tokens
// and character trigrams so local x-ray servicemap + serve-snapshots work offline
// without downloading external GGUF embedding models.

import http from "node:http";

// Ignore SIGHUP so detached runs survive parent shell exit.
process.on("SIGHUP", () => {});

const addr = process.env.EMBED_ADDR || "127.0.0.1:18090";
const dims = Number(process.env.EMBED_DIMS || "256");
const [host, portStr] = addr.includes(":") ? addr.split(":") : ["127.0.0.1", addr];
const port = Number(portStr || "18090");

function fnv1a(str) {
  let h = 0x811c9dc5;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h;
}

function embed(text) {
  const vec = new Float64Array(dims);
  const norm = String(text || "").toLowerCase();
  const tokens = norm.match(/[a-z0-9._-]+/g) || ["_empty_"];
  for (const tok of tokens) {
    const h1 = fnv1a("w:" + tok);
    vec[h1 % dims] += (h1 & 1) ? 1.0 : -1.0;
    for (let i = 0; i + 3 <= tok.length; i++) {
      const tri = tok.slice(i, i + 3);
      const h2 = fnv1a("t:" + tri);
      vec[h2 % dims] += ((h2 & 1) ? 0.5 : -0.5);
    }
  }
  let mag = 0;
  for (let i = 0; i < dims; i++) mag += vec[i] * vec[i];
  mag = Math.sqrt(mag) || 1;
  const out = new Array(dims);
  for (let i = 0; i < dims; i++) out[i] = vec[i] / mag;
  return out;
}

const server = http.createServer((req, res) => {
  if (req.method === "GET" && req.url === "/healthz") {
    res.writeHead(200, { "content-type": "text/plain" });
    res.end("ok\n");
    return;
  }
  if (req.method === "POST" && req.url === "/v1/embeddings") {
    let body = "";
    req.on("data", (chunk) => { body += chunk; });
    req.on("end", () => {
      try {
        const payload = JSON.parse(body || "{}");
        const inputs = Array.isArray(payload.input) ? payload.input : [payload.input ?? ""];
        const data = inputs.map((item, index) => ({
          object: "embedding",
          index,
          embedding: embed(item),
        }));
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ object: "list", model: payload.model || "local-hash", data }));
      } catch (err) {
        res.writeHead(400, { "content-type": "application/json" });
        res.end(JSON.stringify({ error: { message: String(err) } }));
      }
    });
    return;
  }
  res.writeHead(404, { "content-type": "application/json" });
  res.end(JSON.stringify({ error: { message: "not found" } }));
});

server.listen(port, host, () => {
  console.error(`local-embedder listening on http://${host}:${port} (dims=${dims})`);
});
