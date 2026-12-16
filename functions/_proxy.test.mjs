import { test } from "node:test";
import assert from "node:assert/strict";
import { handleBsbRequest, resolveUpstreams } from "./_proxy.js";

function makeContext(url, env = {}) {
	return {
		request: new Request(url),
		env: { BSB_PRIMARY_ORIGIN: "https://upstream.example.com", ...env },
		waitUntil(p) {
			this.pending = p;
		},
	};
}

test("cacheable GET is stored in Cache API and second request hits", async () => {
	const store = new Map();
	globalThis.caches = {
		async open() {
			return {
				async match(key) {
					const hit = store.get(key.url);
					return hit ? hit.clone() : undefined;
				},
				async put(key, res) {
					store.set(key.url, res);
				},
			};
		},
	};
	let upstreamCalls = 0;
	const originalFetch = globalThis.fetch;
	globalThis.fetch = async () => {
		upstreamCalls++;
		return new Response(JSON.stringify([{ segment: [] }]), {
			status: 200,
			headers: { "Content-Type": "application/json" },
		});
	};
	try {
		const url = "https://bsb.example.com/api/skipSegments/0000?b=2&a=1";
		const first = await handleBsbRequest(makeContext(url));
		assert.equal(first.status, 200);
		assert.equal(first.headers.get("x-bsb-cache"), "miss");
		assert.match(first.headers.get("cache-control"), /s-maxage=1200/);
		await first.text();

		// 參數順序不同也應命中同一快取鍵
		const second = await handleBsbRequest(
			makeContext("https://bsb.example.com/api/skipSegments/0000?a=1&b=2"),
		);
		assert.equal(second.headers.get("x-bsb-cache"), "hit");
		assert.equal(upstreamCalls, 1);
		await second.text();
	} finally {
		globalThis.fetch = originalFetch;
		delete globalThis.caches;
	}
});

test("BSB_EDGE_CACHE_TTL_SEC=0 disables edge cache", async () => {
	let cacheOpened = false;
	globalThis.caches = {
		async open() {
			cacheOpened = true;
			throw new Error("should not be called");
		},
	};
	const originalFetch = globalThis.fetch;
	globalThis.fetch = async () =>
		new Response("[]", {
			status: 200,
			headers: { "Content-Type": "application/json" },
		});
	try {
		const res = await handleBsbRequest(
			makeContext("https://bsb.example.com/api/skipSegments/0000", {
				BSB_EDGE_CACHE_TTL_SEC: "0",
			}),
		);
		assert.equal(res.status, 200);
		assert.equal(cacheOpened, false);
		await res.text();
	} finally {
		globalThis.fetch = originalFetch;
		delete globalThis.caches;
	}
});

test("TTL=0 returns no-store and 404 is cached", async () => {
	const store = new Map();
	globalThis.caches = {
		async open() {
			return {
				async match(key) {
					const hit = store.get(key.url);
					return hit ? hit.clone() : undefined;
				},
				async put(key, res) {
					store.set(key.url, res);
				},
			};
		},
	};
	const originalFetch = globalThis.fetch;
	let calls = 0;
	globalThis.fetch = async () => {
		calls++;
		return new Response("not found", { status: 404 });
	};
	try {
		const off = await handleBsbRequest(
			makeContext("https://bsb.example.com/api/skipSegments/0000", {
				BSB_EDGE_CACHE_TTL_SEC: "0",
			}),
		);
		assert.equal(off.headers.get("cache-control"), "no-store");
		await off.text();

		const first = await handleBsbRequest(
			makeContext("https://bsb.example.com/api/skipSegments/ffff"),
		);
		assert.equal(first.status, 404);
		assert.equal(first.headers.get("x-bsb-cache"), "miss");
		await first.text();
		const second = await handleBsbRequest(
			makeContext("https://bsb.example.com/api/skipSegments/ffff"),
		);
		assert.equal(second.headers.get("x-bsb-cache"), "hit");
		assert.equal(calls, 2);
		await second.text();
	} finally {
		globalThis.fetch = originalFetch;
		delete globalThis.caches;
	}
});

test("EdgeOne _proxy.js: resolveUpstreams supports primary-first, vps-first, and BSB_UPSTREAMS", () => {
	const primaryFirst = resolveUpstreams(
		{
			BSB_PRIMARY_ORIGIN: "https://primary.test/",
			BSB_VPS_ORIGIN: "https://vps.test/",
			BSB_FALLBACK_ORIGIN: "https://fallback.test/",
		},
		"GET",
		true,
	);
	assert.deepEqual(primaryFirst, [
		{ label: "primary", origin: "https://primary.test" },
		{ label: "vps", origin: "https://vps.test" },
		{ label: "fallback", origin: "https://fallback.test" },
	]);

	const vpsFirstRead = resolveUpstreams(
		{
			BSB_PRIMARY_ORIGIN: "https://primary.test",
			BSB_VPS_ORIGIN: "https://vps.test",
			BSB_FALLBACK_ORIGIN: "https://fallback.test",
			BSB_MIRROR_MODE: "vps-first",
		},
		"GET",
		true,
	);
	assert.equal(vpsFirstRead[0].label, "vps");
	assert.equal(vpsFirstRead[1].label, "primary");

	const vpsFirstWrite = resolveUpstreams(
		{
			BSB_PRIMARY_ORIGIN: "https://primary.test",
			BSB_VPS_ORIGIN: "https://vps.test",
			BSB_FALLBACK_ORIGIN: "https://fallback.test",
			BSB_MIRROR_MODE: "vps-first",
		},
		"POST",
		false,
	);
	assert.equal(vpsFirstWrite[0].label, "primary");
	assert.equal(vpsFirstWrite[1].label, "vps");

	const customList = resolveUpstreams(
		{ BSB_UPSTREAMS: "https://a.test/, https://b.test, https://a.test" },
		"GET",
		true,
	);
	assert.deepEqual(customList, [
		{ label: "upstream-1", origin: "https://a.test" },
		{ label: "upstream-2", origin: "https://b.test" },
	]);
});

test("EdgeOne _proxy.js: caching, no-store on /api/update and X-SKIP-CACHE, 304, /mirror, and failover", async () => {
	const origFetch = globalThis.fetch;
	const calls = [];
	const env = {
		BSB_PRIMARY_ORIGIN: "https://primary.example",
		BSB_VPS_ORIGIN: "https://vps.example",
		BSB_FALLBACK_ORIGIN: "https://fallback.example",
		BSB_UPSTREAM_TIMEOUT_MS: "100",
	};

	try {
		let mode = "normal";
		globalThis.fetch = async (url, init) => {
			calls.push({ url, method: init.method });
			if (url.startsWith("https://primary.example")) {
				if (mode === "primary-502") {
					return new Response("bad gateway", { status: 502 });
				}
				if (mode === "primary-timeout") {
					return new Promise((_, reject) => {
						init.signal.addEventListener("abort", () => {
							const err = new Error("Aborted");
							err.name = "AbortError";
							reject(err);
						});
					});
				}
				if (url.includes("/api/update")) {
					return new Response(JSON.stringify({ version: "1.0" }), {
						status: 200,
						headers: { "content-type": "application/json" },
					});
				}
				if (init.headers.get("if-none-match") === '"etag-1"') {
					return new Response(null, {
						status: 304,
						headers: { etag: '"etag-1"' },
					});
				}
				return new Response(JSON.stringify([{ videoID: "BV1xx", segments: [] }]), {
					status: 200,
					headers: { "content-type": "application/json", etag: '"etag-1"' },
				});
			}
			if (url.startsWith("https://vps.example")) {
				return new Response(JSON.stringify([{ videoID: "BV1vps", segments: [] }]), {
					status: 200,
					headers: { "content-type": "application/json" },
				});
			}
			return new Response("unexpected", { status: 500 });
		};

		// 1. Cacheable skipSegments gets stale-if-error=86400
		const res1 = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/api/skipSegments/0000"),
			env,
		});
		assert.equal(res1.status, 200);
		assert.equal(res1.headers.get("X-BSB-Upstream"), "primary");
		assert.match(res1.headers.get("Cache-Control"), /stale-if-error=86400/);

		// 2. /api/update stays no-store
		const resUpdate = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/api/update"),
			env,
		});
		assert.equal(resUpdate.headers.get("Cache-Control"), "no-store");

		// 3. X-SKIP-CACHE forces no-store
		const resSkipCache = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/api/skipSegments/0000", {
				headers: { "X-SKIP-CACHE": "1" },
			}),
			env,
		});
		assert.equal(resSkipCache.headers.get("Cache-Control"), "no-store");

		// 4. 304 preserves ETag
		const res304 = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/api/skipSegments/0000", {
				headers: { "If-None-Match": '"etag-1"' },
			}),
			env,
		});
		assert.equal(res304.status, 304);
		assert.equal(res304.headers.get("etag"), '"etag-1"');

		// 5. Primary 502 fails over to VPS
		mode = "primary-502";
		const resFailover502 = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/api/skipSegments/0000"),
			env,
		});
		assert.equal(resFailover502.status, 200);
		assert.equal(resFailover502.headers.get("X-BSB-Upstream"), "vps");

		// 6. Primary timeout fails over to VPS
		mode = "primary-timeout";
		const resFailoverTimeout = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/api/skipSegments/0000"),
			env,
		});
		assert.equal(resFailoverTimeout.status, 200);
		assert.equal(resFailoverTimeout.headers.get("X-BSB-Upstream"), "vps");

		// 7. /mirror info
		const resMirror = await handleBsbRequest({
			request: new Request("https://bsb.nkbe.top/mirror"),
			env,
		});
		assert.equal(resMirror.status, 200);
		const mirrorJson = await resMirror.json();
		assert.equal(mirrorJson.hasIndependentVps, true);
		assert.equal(mirrorJson.configured, true);
		assert.equal(mirrorJson.upstreams.length, 3);
	} finally {
		globalThis.fetch = origFetch;
	}
});

test("EdgeOne _proxy.js: empty env makes zero outbound fetch calls and returns 503 upstream_not_configured", async () => {
	const origFetch = globalThis.fetch;
	let fetchCalls = 0;
	globalThis.fetch = async () => {
		fetchCalls += 1;
		throw new Error("Should not fetch when upstream is unconfigured");
	};

	try {
		assert.deepEqual(resolveUpstreams({}, "GET", true), []);

		const resRoot = await handleBsbRequest({
			request: new Request("https://mirror.example/"),
			env: {},
		});
		assert.equal(resRoot.status, 200);
		const rootJson = await resRoot.json();
		assert.equal(rootJson.configured, false);

		const resMirror = await handleBsbRequest({
			request: new Request("https://mirror.example/mirror"),
			env: {},
		});
		assert.equal(resMirror.status, 200);
		assert.equal((await resMirror.json()).configured, false);

		const resApi = await handleBsbRequest({
			request: new Request("https://mirror.example/api/skipSegments/0000"),
			env: {},
		});
		assert.equal(resApi.status, 503);
		assert.equal((await resApi.json()).error, "upstream_not_configured");
		assert.equal(fetchCalls, 0);
	} finally {
		globalThis.fetch = origFetch;
	}
});
