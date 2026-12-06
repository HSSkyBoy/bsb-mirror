// BilibiliSponsorBlock EdgeOne Edge Mirror Proxy
// 查詢介面於 EdgeOne 邊緣節點短時快取以降低延遲，支援多上游故障切換。
// 不內建任何預設上游網域，所有上游均須由部署者透過環境變數自行指定。

const DEFAULT_MULTI_CACHEABLE_TIMEOUT_MS = 3000;
const DEFAULT_UPSTREAM_TIMEOUT_MS = 5000;

// 唯讀且適合短時邊緣快取的 API 路徑前綴（/api/update 為版本檢查，保持 no-store）
const CACHEABLE_PREFIXES = [
	"/api/skipSegments",
	"/api/lockCategories",
	"/api/getLockCategories",
	"/api/videoLabels",
	"/api/getVideoLabel",
	"/api/segmentInfo",
	"/api/searchSegments",
	"/api/portVideo",
	"/api/contentLabels",
	"/api/overview",
	"/api/communityStats",
	"/api/leaderboard",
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
	"x-skip-cache",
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

function normalizeOrigin(raw) {
	if (typeof raw !== "string") return "";
	return raw.trim().replace(/\/+$/, "");
}

function getEnv(env, key, fallback = "") {
	const raw = env?.[key] ?? globalThis[key];
	const normalized = normalizeOrigin(raw);
	return normalized || fallback;
}

function getRawEnv(env, key, fallback = "") {
	const raw = env?.[key] ?? globalThis[key];
	return typeof raw === "string" && raw.trim() ? raw.trim() : fallback;
}

function isCacheableRead(method, pathname) {
	if (method !== "GET" && method !== "HEAD") return false;
	return CACHEABLE_PREFIXES.some(
		(prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`),
	);
}

function hasSkipCacheHeader(request) {
	const val = request.headers.get("x-skip-cache");
	if (!val) return false;
	const normalized = val.trim().toLowerCase();
	return normalized === "1" || normalized === "true";
}

function corsHeaders(extra = {}) {
	return {
		"Access-Control-Allow-Origin": "*",
		"Access-Control-Allow-Methods": "GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS",
		"Access-Control-Allow-Headers":
			"*, Authorization, Content-Type, X-Ext-Version, X-SKIP-CACHE",
		"Access-Control-Max-Age": "86400",
		"X-BSB-Mirror": "bsb-edgeone-mirror",
		...extra,
	};
}

export function resolveUpstreams(env, method = "GET", isHashRead = false) {
	const customList = getRawEnv(env, "BSB_UPSTREAMS", "");
	if (customList) {
		const seen = new Set();
		const list = [];
		for (const item of customList.split(",")) {
			const origin = normalizeOrigin(item);
			if (!origin || seen.has(origin)) continue;
			seen.add(origin);
			list.push({ label: `upstream-${list.length + 1}`, origin });
		}
		if (list.length > 0) return list;
	}

	const primary = getEnv(env, "BSB_PRIMARY_ORIGIN", "");
	const vps = getEnv(env, "BSB_VPS_ORIGIN", "");
	const fallback = getEnv(env, "BSB_FALLBACK_ORIGIN", "");
	const mode = getRawEnv(env, "BSB_MIRROR_MODE", "primary-first").toLowerCase();
	const writePrimaryFirst =
		getRawEnv(env, "BSB_WRITE_PRIMARY_FIRST", "true").toLowerCase() !== "false";

	const upperMethod = String(method || "GET").toUpperCase();
	const isRead = isHashRead || upperMethod === "GET" || upperMethod === "HEAD";

	let candidates;
	if (mode === "vps-first" && (isRead || !writePrimaryFirst)) {
		candidates = [
			{ label: "vps", origin: vps },
			{ label: "primary", origin: primary },
			{ label: "fallback", origin: fallback },
		];
	} else {
		candidates = [
			{ label: "primary", origin: primary },
			{ label: "vps", origin: vps },
			{ label: "fallback", origin: fallback },
		];
	}

	const seen = new Set();
	const result = [];
	for (const entry of candidates) {
		if (!entry.origin || seen.has(entry.origin)) continue;
		seen.add(entry.origin);
		result.push(entry);
	}
	return result;
}

function getUpstreamTimeoutMs(env, cacheable, upstreamCount) {
	const raw = getRawEnv(env, "BSB_UPSTREAM_TIMEOUT_MS", "");
	if (raw) {
		const parsed = Number(raw);
		if (Number.isFinite(parsed) && parsed > 0) return parsed;
	}
	if (cacheable && upstreamCount > 1) {
		return DEFAULT_MULTI_CACHEABLE_TIMEOUT_MS;
	}
	return DEFAULT_UPSTREAM_TIMEOUT_MS;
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

async function fetchUpstream(origin, pathname, search, method, headers, body, timeoutMs) {
	const targetUrl = `${origin}${pathname}${search}`;
	const controller =
		typeof AbortController === "function" ? new AbortController() : null;
	const timer = controller
		? setTimeout(() => controller.abort(), timeoutMs)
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

function buildClientResponse(
	upstreamRes,
	{ method, cacheable, skipCache, upstreamLabel },
) {
	const headers = new Headers();
	for (const [key, value] of upstreamRes.headers.entries()) {
		if (!STRIPPED_RESPONSE_HEADERS.has(key.toLowerCase())) {
			headers.set(key, value);
		}
	}

	for (const [k, v] of Object.entries(
		corsHeaders({ "X-BSB-Upstream": upstreamLabel }),
	)) {
		headers.set(k, v);
	}

	if (upstreamRes.status === 304) {
		if (skipCache) {
			headers.set("Cache-Control", "no-store");
		}
		return new Response(null, {
			status: 304,
			statusText: upstreamRes.statusText,
			headers,
		});
	}

	if (
		!skipCache &&
		cacheable &&
		(upstreamRes.status === 200 || upstreamRes.status === 404)
	) {
		const sMaxAge = upstreamRes.status === 200 ? 60 : 30;
		headers.set(
			"Cache-Control",
			`public, max-age=30, s-maxage=${sMaxAge}, stale-while-revalidate=120, stale-if-error=86400`,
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

	const primary = getEnv(env, "BSB_PRIMARY_ORIGIN", "");
	const rootRedirect = getEnv(env, "BSB_ROOT_REDIRECT", "");
	const vpsOrigin = getEnv(env, "BSB_VPS_ORIGIN", "");
	const mode = getRawEnv(env, "BSB_MIRROR_MODE", "primary-first").toLowerCase();

	if (url.pathname === "/" || url.pathname === "") {
		const redirectTarget = rootRedirect || (primary ? `${primary}/` : "");
		if (redirectTarget) {
			return Response.redirect(redirectTarget, 302);
		}
		const upstreams = resolveUpstreams(env, "GET", true);
		return new Response(
			method === "HEAD"
				? null
				: JSON.stringify(
						{
							service: "BSB Edge Mirror Proxy",
							host: url.hostname,
							configured: upstreams.length > 0,
							upstreams,
							...(upstreams.length === 0
								? {
										hint: "Set BSB_PRIMARY_ORIGIN, BSB_VPS_ORIGIN, or BSB_UPSTREAMS in environment variables.",
									}
								: {}),
						},
						null,
						2,
					),
			{
				status: 200,
				headers: {
					"Content-Type": "application/json; charset=utf-8",
					"Cache-Control": "no-store",
					...corsHeaders(),
				},
			},
		);
	}

	if (url.pathname === "/mirror" || url.pathname === "/mirror/") {
		const upstreams = resolveUpstreams(env, "GET", true);
		const info = {
			service: "BSB Edge Mirror Proxy",
			host: url.hostname,
			mode,
			configured: upstreams.length > 0,
			upstreams,
			hasIndependentVps: Boolean(vpsOrigin),
			endpoints: {
				capabilities: "/api/capabilities",
				ready: "/api/ready",
				status: "/api/status",
				skipSegments: "/api/skipSegments/:hashPrefix",
			},
		};
		return new Response(
			method === "HEAD" ? null : JSON.stringify(info, null, 2),
			{
				status: 200,
				headers: {
					"Content-Type": "application/json; charset=utf-8",
					"Cache-Control": "public, max-age=60",
					...corsHeaders(),
				},
			},
		);
	}

	const cacheable = isCacheableRead(method, url.pathname);
	const skipCache = hasSkipCacheHeader(request);
	const upstreams = resolveUpstreams(env, method, cacheable);

	if (upstreams.length === 0) {
		return new Response(
			JSON.stringify({
				ok: false,
				error: "upstream_not_configured",
				detail:
					"Set BSB_PRIMARY_ORIGIN, BSB_VPS_ORIGIN, or BSB_UPSTREAMS in environment variables.",
			}),
			{
				status: 503,
				headers: {
					"Content-Type": "application/json; charset=utf-8",
					"Cache-Control": "no-store",
					...corsHeaders(),
				},
			},
		);
	}

	const timeoutMs = getUpstreamTimeoutMs(env, cacheable, upstreams.length);
	const upstreamHeaders = buildUpstreamHeaders(request);
	const body =
		method === "GET" || method === "HEAD" ? null : await request.arrayBuffer();

	let lastError = null;
	for (let i = 0; i < upstreams.length; i++) {
		const { label, origin } = upstreams[i];
		const isLast = i === upstreams.length - 1;
		try {
			const res = await fetchUpstream(
				origin,
				url.pathname,
				url.search,
				method,
				upstreamHeaders,
				body,
				timeoutMs,
			);
			if (res.status < 500 || isLast) {
				return buildClientResponse(res, {
					method,
					cacheable,
					skipCache,
					upstreamLabel: label,
				});
			}
			lastError = new Error(`Upstream ${label} returned HTTP ${res.status}`);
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
