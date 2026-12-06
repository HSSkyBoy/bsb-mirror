// BilibiliSponsorBlock EdgeOne Edge Mirror Proxy (bsb.nkbe.top)
// 查詢介面於 EdgeOne 邊緣節點短時快取以降低中國大陸延遲；寫入與動態介面即時透傳主站。

const DEFAULT_PRIMARY = "https://bsb.prts.cc";
const DEFAULT_FALLBACK = "https://bsb.mugendaimewtype.com";
const UPSTREAM_TIMEOUT_MS = 8000;

// 唯讀且適合短時邊緣快取的 API 路徑前綴
const CACHEABLE_PREFIXES = [
	"/api/skipSegments",
	"/api/lockCategories",
	"/api/getLockCategories",
	"/api/videoLabels",
	"/api/getVideoLabel",
	"/api/segmentInfo",
	"/api/searchSegments",
	"/api/update",
];

const FORWARDED_REQUEST_HEADERS = [
	"accept",
	"accept-language",
	"authorization",
	"content-type",
	"if-none-match",
	"if-modified-since",
	"user-agent",
	"x-ext-version",
];

const STRIPPED_RESPONSE_HEADERS = new Set([
	"alt-svc",
	"cf-cache-status",
	"cf-ray",
	"connection",
	"content-encoding",
	"content-length",
	"keep-alive",
	"nel",
	"report-to",
	"server",
	"transfer-encoding",
]);

function getEnv(env, key, fallback) {
	const raw = env?.[key] ?? globalThis[key];
	return typeof raw === "string" && raw.trim() ? raw.trim().replace(/\/$/, "") : fallback;
}

function isCacheableRead(method, pathname) {
	if (method !== "GET" && method !== "HEAD") return false;
	return CACHEABLE_PREFIXES.some((prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`));
}

function corsHeaders(extra = {}) {
	return {
		"Access-Control-Allow-Origin": "*",
		"Access-Control-Allow-Methods": "GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS",
		"Access-Control-Allow-Headers": "*, Authorization, Content-Type, X-Ext-Version",
		"Access-Control-Max-Age": "86400",
		"X-BSB-Mirror": "nkbe-edgeone",
		...extra,
	};
}

function buildUpstreamHeaders(request) {
	const out = new Headers();
	for (const name of FORWARDED_REQUEST_HEADERS) {
		const val = request.headers.get(name);
		if (val) out.set(name, val);
	}
	const clientIp =
		request.headers.get("eo-connecting-ip") ||
		request.headers.get("x-forwarded-for")?.split(",")[0]?.trim();
	if (clientIp) {
		out.set("x-forwarded-for", clientIp);
	}
	return out;
}

async function fetchUpstream(origin, pathname, search, method, headers, body) {
	const targetUrl = `${origin}${pathname}${search}`;
	const controller =
		typeof AbortController === "function" ? new AbortController() : null;
	const timer = controller
		? setTimeout(() => controller.abort(), UPSTREAM_TIMEOUT_MS)
		: null;
	const init = {
		method,
		headers,
		redirect: "manual",
		...(controller ? { signal: controller.signal } : {}),
	};
	if (body !== null && method !== "GET" && method !== "HEAD") {
		init.body = body;
	}
	try {
		return await fetch(targetUrl, init);
	} finally {
		if (timer !== null) clearTimeout(timer);
	}
}

function buildClientResponse(upstreamRes, { method, cacheable, upstreamLabel }) {
	const headers = new Headers();
	for (const [key, value] of upstreamRes.headers.entries()) {
		if (!STRIPPED_RESPONSE_HEADERS.has(key.toLowerCase())) {
			headers.set(key, value);
		}
	}

	for (const [k, v] of Object.entries(corsHeaders({ "X-BSB-Upstream": upstreamLabel }))) {
		headers.set(k, v);
	}

	if (cacheable && (upstreamRes.status === 200 || upstreamRes.status === 404)) {
		const sMaxAge = upstreamRes.status === 200 ? 60 : 30;
		headers.set(
			"Cache-Control",
			`public, max-age=30, s-maxage=${sMaxAge}, stale-while-revalidate=120`,
		);
	} else {
		headers.set("Cache-Control", "no-store");
	}

	return new Response(method === "HEAD" ? null : upstreamRes.body, {
		status: upstreamRes.status,
		statusText: upstreamRes.statusText,
		headers,
	});
}

export async function handleBsbRequest(context) {
	const { request, env } = context;
	const url = new URL(request.url);
	const method = request.method.toUpperCase();

	if (method === "OPTIONS") {
		return new Response(null, {
			status: 204,
			headers: corsHeaders(),
		});
	}

	const primary = getEnv(env, "BSB_PRIMARY_ORIGIN", DEFAULT_PRIMARY);
	const fallback = getEnv(env, "BSB_FALLBACK_ORIGIN", DEFAULT_FALLBACK);

	// 根路徑直接跳轉至主站首頁
	if (url.pathname === "/" || url.pathname === "") {
		return Response.redirect(`${primary}/`, 302);
	}

	if (url.pathname === "/mirror" || url.pathname === "/mirror/") {
		const info = {
			service: "BilibiliSponsorBlock NkBe Mirror",
			host: url.hostname,
			primary,
			fallback,
			endpoints: {
				capabilities: "/api/capabilities",
				status: "/api/status",
				skipSegments: "/api/skipSegments/:hashPrefix",
			},
		};
		return new Response(method === "HEAD" ? null : JSON.stringify(info, null, 2), {
			status: 200,
			headers: {
				"Content-Type": "application/json; charset=utf-8",
				"Cache-Control": "public, max-age=60",
				...corsHeaders(),
			},
		});
	}

	const cacheable = isCacheableRead(method, url.pathname);
	const upstreamHeaders = buildUpstreamHeaders(request);
	const body =
		method === "GET" || method === "HEAD" ? null : await request.arrayBuffer();

	let lastError = null;
	try {
		const primaryRes = await fetchUpstream(
			primary,
			url.pathname,
			url.search,
			method,
			upstreamHeaders,
			body,
		);
		if (primaryRes.status < 500 || !fallback || fallback === primary) {
			return buildClientResponse(primaryRes, {
				method,
				cacheable,
				upstreamLabel: "primary",
			});
		}
		lastError = new Error(`Primary upstream returned HTTP ${primaryRes.status}`);
	} catch (err) {
		lastError = err;
	}

	// 主站發生 5xx 或連線逾時，自動切換至備用上游
	if (fallback && fallback !== primary) {
		try {
			const fallbackRes = await fetchUpstream(
				fallback,
				url.pathname,
				url.search,
				method,
				upstreamHeaders,
				body,
			);
			return buildClientResponse(fallbackRes, {
				method,
				cacheable,
				upstreamLabel: "fallback",
			});
		} catch (err) {
			lastError = err;
		}
	}

	return new Response(
		JSON.stringify({
			ok: false,
			error: "upstream_unavailable",
			detail: lastError instanceof Error ? lastError.message : "unknown_error",
		}),
		{
			status: 502,
			headers: {
				"Content-Type": "application/json; charset=utf-8",
				"Cache-Control": "no-store",
				...corsHeaders(),
			},
		},
	);
}
