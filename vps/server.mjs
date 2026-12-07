import crypto from "node:crypto";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { openMirrorDb, sha256Hex, videoPrefix4 } from "./db.mjs";
import { createSyncer } from "./sync.mjs";

const MAX_BODY_BYTES = 512 * 1024;
const MAX_INFLIGHT_SWR = 64;
const PREFIX_REGEX = /^[0-9a-f]{4,32}$/i;
const BREAKER_BACKOFF_MS = [60_000, 120_000, 300_000];
const KV_CACHEABLE_PATHS = new Set([
	"/api/overview",
	"/api/communityStats",
	"/api/leaderboard",
	"/api/contentLabels/categories",
	"/api/contentLabels/list",
	"/api/contentLabels",
]);

function corsHeaders(extra = {}) {
	return {
		"Access-Control-Allow-Origin": "*",
		"Access-Control-Allow-Methods": "GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS",
		"Access-Control-Allow-Headers":
			"*, Authorization, Content-Type, X-Ext-Version, X-SKIP-CACHE",
		"Access-Control-Max-Age": "86400",
		"X-BSB-Mirror": "bsb-vps-mirror",
		...extra,
	};
}

function sendJson(res, status, data, extraHeaders = {}, isHead = false) {
	const body = JSON.stringify(data);
	res.writeHead(status, {
		"Content-Type": "application/json; charset=utf-8",
		"Cache-Control": "no-store",
		...corsHeaders(extraHeaders),
	});
	res.end(isHead ? undefined : body);
}

function sendText(res, status, text, extraHeaders = {}, isHead = false) {
	res.writeHead(status, {
		"Content-Type": "text/plain; charset=utf-8",
		"Cache-Control": "no-store",
		...corsHeaders(extraHeaders),
	});
	res.end(isHead ? undefined : text);
}

async function readBodyBuffer(req, maxBytes = MAX_BODY_BYTES) {
	const chunks = [];
	let total = 0;
	for await (const chunk of req) {
		total += chunk.length;
		if (total > maxBytes) {
			const err = new Error("Payload too large");
			err.statusCode = 413;
			throw err;
		}
		chunks.push(chunk);
	}
	return Buffer.concat(chunks);
}

// Node 的 fetch 失敗時 message 只有 "fetch failed"，真正原因（ECONNREFUSED、ENOTFOUND、
// 憑證錯誤等）在 err.cause 裡，記日誌時一併帶出
function describeError(err) {
	if (!(err instanceof Error)) return String(err);
	const cause = err.cause;
	if (!cause || typeof cause !== "object") return err.message;
	const code = typeof cause.code === "string" ? cause.code : "";
	let causeMessage = typeof cause.message === "string" ? cause.message : "";
	// 同時嘗試 IPv4 / IPv6 時 cause 是 AggregateError，message 可能是空的，改用各個子錯誤
	if (!causeMessage && Array.isArray(cause.errors)) {
		causeMessage = cause.errors
			.map((e) => (e && typeof e.message === "string" ? e.message : ""))
			.filter(Boolean)
			.join("; ");
	}
	const detail =
		code && causeMessage && !causeMessage.includes(code)
			? `${code}: ${causeMessage}`
			: causeMessage || code;
	return detail && !err.message.includes(detail)
		? `${err.message} (cause: ${detail})`
		: err.message;
}

// 限流用的錯誤類型：HTTP 狀態碼、底層錯誤代碼，否則用訊息本身
function errorKind(err) {
	if (err && typeof err.status === "number") return `HTTP ${err.status}`;
	const cause = err?.cause;
	const code =
		(typeof cause?.code === "string" && cause.code) ||
		(Array.isArray(cause?.errors) && cause.errors.find((e) => typeof e?.code === "string")?.code) ||
		(typeof err?.code === "string" && err.code);
	if (code) return code;
	return err instanceof Error ? err.message : String(err);
}

function parseArrayParam(searchParams, singularKey, pluralKey) {
	const plural = searchParams.get(pluralKey);
	if (plural !== null) {
		const parsed = JSON.parse(plural);
		if (!Array.isArray(parsed) || parsed.some((v) => typeof v !== "string")) {
			throw new Error(`Invalid ${pluralKey}`);
		}
		return parsed;
	}
	const singulars = searchParams.getAll(singularKey);
	if (singulars.length > 0) {
		return singulars;
	}
	return null;
}

function generateSegmentUuid() {
	// 65 hex characters matching bsb-server's /^[a-f0-9]{65}$/ format
	return `${crypto.randomBytes(32).toString("hex")}0`;
}

export function createMirrorServer(options = {}) {
	const dataDir = path.resolve(options.dataDir || process.env.DATA_DIR || "./data");
	const dbPath = path.resolve(
		options.dbPath ||
			process.env.DB_PATH ||
			path.join(dataDir, "bsb-mirror.sqlite"),
	);
	const host = options.host ?? process.env.HOST ?? "0.0.0.0";
	const port = Number(options.port ?? process.env.PORT ?? 9876);
	const upstreamPrimary = String(
		options.upstreamPrimary ?? process.env.UPSTREAM_PRIMARY ?? "",
	)
		.trim()
		.replace(/\/+$/, "");
	const hasUpstream = Boolean(upstreamPrimary);
	// 預設不在公開狀態頁輸出上游位址、主機名與錯誤原文；
	// 設為 true / 1 / yes / on（不分大小寫）可恢復完整輸出；程式內傳入的非布林值也套用同一規則
	const statusExposeDetailsRaw =
		options.statusExposeDetails ?? process.env.STATUS_EXPOSE_DETAILS;
	const statusExposeDetails =
		typeof statusExposeDetailsRaw === "boolean"
			? statusExposeDetailsRaw
			: /^(1|true|yes|on)$/i.test(String(statusExposeDetailsRaw ?? "").trim());
	const upstreamErrorLogIntervalRaw = Number(options.upstreamErrorLogIntervalMs ?? 60_000);
	// 非法值改用 60 秒，避免限流永遠不放行、錯誤完全不進日誌
	const upstreamErrorLogIntervalMs =
		Number.isFinite(upstreamErrorLogIntervalRaw) && upstreamErrorLogIntervalRaw >= 0
			? upstreamErrorLogIntervalRaw
			: 60_000;
	const upstreamTimeoutMs = Number(
		options.upstreamTimeoutMs ?? process.env.UPSTREAM_TIMEOUT_MS ?? 5000,
	);
	const serveStrategy = String(
		options.serveStrategy || process.env.SERVE_STRATEGY || "local-first",
	).toLowerCase();
	const cacheTtlMs =
		Number(options.cacheTtlSec ?? process.env.CACHE_TTL_SEC ?? 300) * 1000;
	const kvTtlMs =
		Number(options.kvTtlSec ?? process.env.KV_TTL_SEC ?? 300) * 1000;
	const survivalWrites =
		options.survivalWrites ?? process.env.SURVIVAL_WRITES !== "false";
	const syncEnabled =
		options.syncEnabled ?? process.env.SYNC_ENABLED !== "false";
	const probeIntervalMs = Number(options.probeIntervalMs ?? 60_000);
	const fetchImpl = options.fetchImpl || globalThis.fetch;
	const logger = options.logger || console;

	const db = openMirrorDb(dbPath);
	const startTime = Date.now();

	const breaker = {
		consecutiveFailures: 0,
		openUntil: 0,
		backoffLevel: 0,
		lastOkAt: 0,
		lastError: null,
	};

	const inflightSWR = new Map();
	const inflightPrefixFetch = new Map();

	function isUpstreamBlocked() {
		if (!hasUpstream) return true;
		return Date.now() < breaker.openUntil;
	}

	function isUpstreamHealthy() {
		if (!hasUpstream) return false;
		return !isUpstreamBlocked() && breaker.consecutiveFailures < 3;
	}

	function isSurvivalMode() {
		return !isUpstreamHealthy();
	}

	function recordUpstreamSuccess() {
		breaker.consecutiveFailures = 0;
		breaker.openUntil = 0;
		breaker.backoffLevel = 0;
		breaker.lastOkAt = Date.now();
		breaker.lastError = null;
	}

	// 公開狀態頁預設隱藏錯誤原文，因此原文寫進伺服器日誌。
	// 同步器每個前綴的錯誤訊息都不同，所以按錯誤類型（HTTP 狀態碼、錯誤代碼、逾時）限流：
	// 類型改變時立刻記錄，同類型每個間隔最多記一筆，並附上期間略過的次數；
	// 長時間斷線時每個間隔仍會再記一次。
	let upstreamErrorLoggedAt = 0;
	let upstreamErrorLoggedKind = null;
	let upstreamErrorsSuppressed = 0;

	// context: { path, timedOut }，由 fetchFromUpstream 提供；同步器的錯誤訊息本身已含 URL
	function recordUpstreamFailure(err, context = {}) {
		breaker.consecutiveFailures += 1;
		const message = err instanceof Error ? err.message : String(err);
		const now = Date.now();
		const kind = context.timedOut ? "timeout" : errorKind(err);
		if (
			kind !== upstreamErrorLoggedKind ||
			now - upstreamErrorLoggedAt >= upstreamErrorLogIntervalMs
		) {
			const where = context.path ? ` ${context.path}` : "";
			const detail = context.timedOut
				? `timed out after ${upstreamTimeoutMs} ms`
				: describeError(err);
			const suppressed =
				upstreamErrorsSuppressed > 0
					? ` (${upstreamErrorsSuppressed} failures not logged since last message)`
					: "";
			logger.warn?.(`[upstream] request failed${where}: ${detail}${suppressed}`);
			upstreamErrorLoggedAt = now;
			upstreamErrorLoggedKind = kind;
			upstreamErrorsSuppressed = 0;
		} else {
			upstreamErrorsSuppressed += 1;
		}
		breaker.lastError = message;
		if (breaker.consecutiveFailures >= 3) {
			const delay =
				BREAKER_BACKOFF_MS[
					Math.min(breaker.backoffLevel, BREAKER_BACKOFF_MS.length - 1)
				];
			breaker.openUntil = Date.now() + delay;
			breaker.backoffLevel = Math.min(
				breaker.backoffLevel + 1,
				BREAKER_BACKOFF_MS.length - 1,
			);
		}
	}

	async function fetchFromUpstream(pathnameAndSearch, init = {}) {
		if (!hasUpstream) {
			throw new Error("Upstream is not configured");
		}
		const controller = new AbortController();
		const timer = setTimeout(() => controller.abort(), upstreamTimeoutMs);
		if (typeof timer.unref === "function") timer.unref();
		try {
			const res = await fetchImpl(`${upstreamPrimary}${pathnameAndSearch}`, {
				...init,
				signal: controller.signal,
			});
			if (res.status >= 500) {
				const err = new Error(`Upstream returned HTTP ${res.status}`);
				err.status = res.status;
				recordUpstreamFailure(err, { path: pathnameAndSearch });
			} else {
				recordUpstreamSuccess();
			}
			return res;
		} catch (err) {
			recordUpstreamFailure(err, {
				path: pathnameAndSearch,
				timedOut: controller.signal.aborted,
			});
			throw err;
		} finally {
			clearTimeout(timer);
		}
	}

	const probeTimer = setInterval(async () => {
		if (!hasUpstream) return;
		if (!isUpstreamBlocked() && breaker.consecutiveFailures === 0) return;
		try {
			const controller = new AbortController();
			const timer = setTimeout(() => controller.abort(), upstreamTimeoutMs);
			if (typeof timer.unref === "function") timer.unref();
			try {
				const res = await fetchImpl(`${upstreamPrimary}/api/ready`, {
					method: "GET",
					signal: controller.signal,
				});
				if (res.ok) {
					recordUpstreamSuccess();
				}
			} finally {
				clearTimeout(timer);
			}
		} catch {
			// Keep circuit open until next probe
		}
	}, probeIntervalMs);
	if (typeof probeTimer.unref === "function") probeTimer.unref();

	const syncer = createSyncer({
		db,
		upstreamOrigin: upstreamPrimary,
		ratePerSec: Number(
			options.syncRatePerSec ?? process.env.SYNC_RATE_PER_SEC ?? 6,
		),
		concurrency: Number(
			options.syncConcurrency ?? process.env.SYNC_CONCURRENCY ?? 2,
		),
		intervalHours: Number(
			options.syncIntervalHours ?? process.env.SYNC_INTERVAL_HOURS ?? 12,
		),
		syncSupplementary:
			options.syncSupplementary ?? process.env.SYNC_SUPPLEMENTARY !== "false",
		minFreeDiskMb: Number(
			options.minFreeDiskMb ?? process.env.MIN_FREE_DISK_MB ?? 512,
		),
		fetchImpl,
		isUpstreamBlocked,
		onUpstreamSuccess: recordUpstreamSuccess,
		onUpstreamFailure: recordUpstreamFailure,
		logger,
	});

	async function refreshPrefixFromUpstream(endpoint, prefix4) {
		const key = `${endpoint}:${prefix4}`;
		if (inflightPrefixFetch.has(key)) {
			return inflightPrefixFetch.get(key);
		}
		const promise = (async () => {
			const existing = db.getPrefixSnapshot(endpoint, prefix4);
			const headers = { Accept: "application/json" };
			if (existing?.etag) headers["If-None-Match"] = existing.etag;

			const res = await fetchFromUpstream(`/api/${endpoint}/${prefix4}`, {
				method: "GET",
				headers,
			});
			const now = Date.now();
			const respEtag = res.headers.get("etag");

			if (res.status === 304 && existing) {
				db.touchPrefixSnapshot(endpoint, prefix4, respEtag, now);
				return {
					snapshot: db.getPrefixSnapshot(endpoint, prefix4),
					source: "upstream-304",
				};
			}
			if (res.status === 404) {
				db.putPrefixSnapshot(endpoint, prefix4, [], respEtag, now);
				return {
					snapshot: db.getPrefixSnapshot(endpoint, prefix4),
					source: "upstream-live",
				};
			}
			if (!res.ok) {
				throw new Error(`Upstream ${endpoint}/${prefix4} HTTP ${res.status}`);
			}
			const text = await res.text();
			db.putPrefixSnapshot(endpoint, prefix4, text, respEtag, now);
			return {
				snapshot: db.getPrefixSnapshot(endpoint, prefix4),
				source: "upstream-live",
			};
		})().finally(() => {
			inflightPrefixFetch.delete(key);
		});
		inflightPrefixFetch.set(key, promise);
		return promise;
	}

	function scheduleBackgroundRefresh(endpoint, prefix4) {
		const key = `${endpoint}:${prefix4}`;
		if (
			isUpstreamBlocked() ||
			inflightSWR.has(key) ||
			inflightSWR.size >= MAX_INFLIGHT_SWR
		) {
			return;
		}
		const task = refreshPrefixFromUpstream(endpoint, prefix4)
			.catch(() => {})
			.finally(() => {
				inflightSWR.delete(key);
			});
		inflightSWR.set(key, task);
	}

	async function resolvePrefixSnapshot(endpoint, prefix4, skipCache) {
		const existing = db.getPrefixSnapshot(endpoint, prefix4);

		if (skipCache && !isUpstreamBlocked()) {
			try {
				return await refreshPrefixFromUpstream(endpoint, prefix4);
			} catch {
				if (existing) return { snapshot: existing, source: "local-sqlite" };
				return { snapshot: { items: [], etag: null, updatedAt: 0 }, source: "local-survival" };
			}
		}

		if (serveStrategy === "upstream-first" && !isUpstreamBlocked()) {
			try {
				return await refreshPrefixFromUpstream(endpoint, prefix4);
			} catch {
				if (existing) return { snapshot: existing, source: "local-sqlite" };
				return { snapshot: { items: [], etag: null, updatedAt: 0 }, source: "local-survival" };
			}
		}

		if (existing) {
			if (Date.now() - existing.updatedAt > cacheTtlMs) {
				scheduleBackgroundRefresh(endpoint, prefix4);
			}
			return { snapshot: existing, source: "local-sqlite" };
		}

		if (!isUpstreamBlocked()) {
			try {
				return await refreshPrefixFromUpstream(endpoint, prefix4);
			} catch {
				return {
					snapshot: { items: [], etag: null, updatedAt: 0 },
					source: "local-survival",
				};
			}
		}

		return {
			snapshot: { items: [], etag: null, updatedAt: 0 },
			source: "local-survival",
		};
	}

	function mergeAndFilterSkipSegments({
		snapshotItems,
		prefix4,
		fullPrefix,
		exactVideoID,
		cid,
		categories,
		actionTypes,
	}) {
		const byVideo = new Map();
		const seenUuids = new Set();

		for (const videoEntry of snapshotItems) {
			if (!videoEntry?.videoID || !Array.isArray(videoEntry.segments)) continue;
			if (exactVideoID && videoEntry.videoID !== exactVideoID) continue;
			if (
				fullPrefix &&
				fullPrefix.length > 4 &&
				!sha256Hex(videoEntry.videoID).startsWith(fullPrefix)
			) {
				continue;
			}
			const list = [];
			for (const seg of videoEntry.segments) {
				if (seg?.UUID) seenUuids.add(seg.UUID);
				list.push({ ...seg });
			}
			byVideo.set(videoEntry.videoID, list);
		}

		const localRows = exactVideoID
			? db.getLocalSegmentsByVideo(exactVideoID)
			: db.getLocalSegmentsByPrefix(prefix4);
		for (const row of localRows) {
			if (
				fullPrefix &&
				fullPrefix.length > 4 &&
				!sha256Hex(row.video_id).startsWith(fullPrefix)
			) {
				continue;
			}
			if (seenUuids.has(row.uuid)) continue;
			seenUuids.add(row.uuid);
			let list = byVideo.get(row.video_id);
			if (!list) {
				list = [];
				byVideo.set(row.video_id, list);
			}
			list.push({
				cid: row.cid,
				category: row.category,
				actionType: row.action_type,
				segment: [row.start_time, row.end_time],
				UUID: row.uuid,
				videoDuration: row.video_duration,
				locked: row.locked,
				votes: row.votes,
				description: row.description,
			});
		}

		const votesMap = db.getLocalVotesMap([...seenUuids]);
		const output = [];

		for (const [videoID, segs] of byVideo.entries()) {
			const filtered = [];
			for (const seg of segs) {
				const delta = votesMap.get(seg.UUID) || 0;
				const effectiveVotes = Number(seg.votes ?? 0) + delta;
				if (effectiveVotes <= -2) continue;
				if (cid && String(seg.cid) !== String(cid)) continue;
				if (categories && !categories.includes(seg.category)) continue;
				if (actionTypes && !actionTypes.includes(seg.actionType)) continue;
				filtered.push(delta !== 0 ? { ...seg, votes: effectiveVotes } : seg);
			}
			if (filtered.length > 0) {
				output.push({ videoID, segments: filtered });
			}
		}

		return output;
	}

	async function handleSkipSegmentsGet(req, res, url, prefixParam, isHead) {
		const skipCache = ["1", "true"].includes(
			String(req.headers["x-skip-cache"] || "").toLowerCase(),
		);
		let categories = null;
		let actionTypes = null;
		try {
			categories = parseArrayParam(url.searchParams, "category", "categories");
			actionTypes = parseArrayParam(
				url.searchParams,
				"actionType",
				"actionTypes",
			);
		} catch {
			return sendText(res, 400, "Invalid query parameter format.", {}, isHead);
		}

		if (prefixParam !== null) {
			if (!PREFIX_REGEX.test(prefixParam)) {
				return sendText(
					res,
					400,
					"Hash prefix does not match format requirements.",
					{},
					isHead,
				);
			}
			const fullPrefix = prefixParam.toLowerCase();
			const prefix4 = fullPrefix.slice(0, 4);
			const { snapshot, source } = await resolvePrefixSnapshot(
				"skipSegments",
				prefix4,
				skipCache,
			);
			const localRev = db.getMeta("local_revision", "0");
			const etag = `"mirror-skipSegments;${prefix4};${snapshot.updatedAt};${localRev}"`;

			if (!skipCache && req.headers["if-none-match"] === etag) {
				res.writeHead(304, {
					ETag: etag,
					"Cache-Control": "no-cache",
					...corsHeaders({ "X-BSB-Data-Source": source }),
				});
				res.end();
				return;
			}

			const output = mergeAndFilterSkipSegments({
				snapshotItems: snapshot.items,
				prefix4,
				fullPrefix,
				cid: null,
				categories,
				actionTypes,
			});

			res.writeHead(200, {
				"Content-Type": "application/json; charset=utf-8",
				"Cache-Control": skipCache ? "no-store" : "no-cache",
				ETag: etag,
				...corsHeaders({ "X-BSB-Data-Source": source }),
			});
			res.end(isHead ? undefined : JSON.stringify(output));
			return;
		}

		const videoID = url.searchParams.get("videoID");
		if (!videoID) {
			return sendText(res, 400, "videoID not specified", {}, isHead);
		}
		const cid = url.searchParams.get("cid") || null;
		const prefix4 = videoPrefix4(videoID);
		const { snapshot, source } = await resolvePrefixSnapshot(
			"skipSegments",
			prefix4,
			skipCache,
		);
		const output = mergeAndFilterSkipSegments({
			snapshotItems: snapshot.items,
			prefix4,
			fullPrefix: null,
			exactVideoID: videoID,
			cid,
			categories,
			actionTypes,
		});
		const segments = output[0]?.segments || [];
		return sendJson(
			res,
			200,
			segments,
			{ "X-BSB-Data-Source": source },
			isHead,
		);
	}

	async function handleSecondaryPrefixGet(
		req,
		res,
		url,
		endpoint,
		prefixParam,
		isHead,
	) {
		const skipCache = ["1", "true"].includes(
			String(req.headers["x-skip-cache"] || "").toLowerCase(),
		);
		let actionTypes = null;
		if (endpoint === "lockCategories") {
			try {
				actionTypes =
					parseArrayParam(url.searchParams, "actionType", "actionTypes") || [
						"skip",
						"mute",
					];
			} catch {
				return sendText(res, 400, "Invalid actionTypes parameter.", {}, isHead);
			}
		}

		if (prefixParam !== null) {
			if (!PREFIX_REGEX.test(prefixParam)) {
				return sendText(
					res,
					400,
					"Hash prefix does not match format requirements.",
					{},
					isHead,
				);
			}
			const fullPrefix = prefixParam.toLowerCase();
			const prefix4 = fullPrefix.slice(0, 4);
			const { snapshot, source } = await resolvePrefixSnapshot(
				endpoint,
				prefix4,
				skipCache,
			);
			const filtered = snapshot.items.filter((item) => {
				const vid = item?.videoID || item?.bvID;
				if (!vid) return false;
				if (fullPrefix.length > 4 && !sha256Hex(vid).startsWith(fullPrefix)) {
					return false;
				}
				if (
					endpoint === "lockCategories" &&
					Array.isArray(item.actionTypes) &&
					actionTypes
				) {
					return item.actionTypes.some((a) => actionTypes.includes(a));
				}
				return true;
			});
			return sendJson(
				res,
				200,
				filtered,
				{ "X-BSB-Data-Source": source },
				isHead,
			);
		}

		const videoID = url.searchParams.get("videoID");
		if (!videoID) {
			return sendText(res, 400, "videoID not specified", {}, isHead);
		}
		const prefix4 = videoPrefix4(videoID);
		const { snapshot, source } = await resolvePrefixSnapshot(
			endpoint,
			prefix4,
			skipCache,
		);
		const cid = url.searchParams.get("cid") || null;

		if (endpoint === "videoLabels") {
			const match = snapshot.items.find((item) => item?.videoID === videoID);
			return sendJson(
				res,
				200,
				match?.segments || [],
				{ "X-BSB-Data-Source": source },
				isHead,
			);
		}
		if (endpoint === "lockCategories") {
			const match = snapshot.items.find((item) => item?.videoID === videoID);
			if (!match || !Array.isArray(match.categories) || match.categories.length === 0) {
				return sendText(res, 404, "Not Found", { "X-BSB-Data-Source": source }, isHead);
			}
			return sendJson(
				res,
				200,
				{
					reason: match.reason || "",
					categories: match.categories,
					actionTypes,
				},
				{ "X-BSB-Data-Source": source },
				isHead,
			);
		}
		if (endpoint === "portVideo") {
			const match = snapshot.items.find(
				(item) =>
					(item?.bvID === videoID || item?.videoID === videoID) &&
					(!cid || String(item.cid) === String(cid)),
			);
			if (!match) {
				return sendText(res, 404, "Not Found", { "X-BSB-Data-Source": source }, isHead);
			}
			return sendJson(res, 200, match, { "X-BSB-Data-Source": source }, isHead);
		}
	}

	async function handleKvGet(req, res, url, isHead) {
		const key = `${url.pathname}${url.search}`;
		const cached = db.getKvCache(key);

		const shouldTryUpstream =
			!isUpstreamBlocked() &&
			(serveStrategy === "upstream-first" ||
				!cached ||
				Date.now() - cached.updatedAt > kvTtlMs);

		if (shouldTryUpstream) {
			try {
				const headers = { Accept: "application/json" };
				if (cached?.etag) headers["If-None-Match"] = cached.etag;
				const upstreamRes = await fetchFromUpstream(key, {
					method: "GET",
					headers,
				});
				if (upstreamRes.status === 304 && cached) {
					db.putKvCache(
						key,
						cached.status,
						cached.contentType,
						cached.body,
						upstreamRes.headers.get("etag") || cached.etag,
						Date.now(),
					);
					res.writeHead(cached.status, {
						"Content-Type": cached.contentType,
						"Cache-Control": "public, max-age=60",
						...corsHeaders({ "X-BSB-Data-Source": "local-kv-304" }),
					});
					res.end(isHead ? undefined : cached.body);
					return;
				}
				if (upstreamRes.ok) {
					const buf = Buffer.from(await upstreamRes.arrayBuffer());
					const contentType =
						upstreamRes.headers.get("content-type") ||
						"application/json; charset=utf-8";
					db.putKvCache(
						key,
						upstreamRes.status,
						contentType,
						buf,
						upstreamRes.headers.get("etag"),
						Date.now(),
					);
					res.writeHead(upstreamRes.status, {
						"Content-Type": contentType,
						"Cache-Control": "public, max-age=60",
						...corsHeaders({ "X-BSB-Data-Source": "upstream-live" }),
					});
					res.end(isHead ? undefined : buf);
					return;
				}
			} catch {
				// Fall back to cached KV below
			}
		}

		if (cached) {
			res.writeHead(cached.status, {
				"Content-Type": cached.contentType,
				"Cache-Control": "public, max-age=30",
				...corsHeaders({ "X-BSB-Data-Source": "local-kv-fallback" }),
			});
			res.end(isHead ? undefined : cached.body);
			return;
		}

		return sendJson(
			res,
			503,
			{ ok: false, error: "upstream_unavailable_no_cache" },
			{ "X-BSB-Data-Source": "local-survival" },
			isHead,
		);
	}

	async function proxyUpstreamRequest(req, res, url, method, bodyBuf, isHead) {
		const forwardHeaders = {};
		for (const name of [
			"accept",
			"accept-language",
			"authorization",
			"content-type",
			"user-agent",
			"x-ext-version",
		]) {
			if (req.headers[name]) forwardHeaders[name] = String(req.headers[name]);
		}
		const upstreamRes = await fetchFromUpstream(`${url.pathname}${url.search}`, {
			method,
			headers: forwardHeaders,
			body:
				method === "GET" || method === "HEAD" || bodyBuf.length === 0
					? undefined
					: bodyBuf,
		});
		if (upstreamRes.status >= 500) {
			throw new Error(`Upstream HTTP ${upstreamRes.status}`);
		}
		const respBuf = Buffer.from(await upstreamRes.arrayBuffer());
		const contentType =
			upstreamRes.headers.get("content-type") || "application/json; charset=utf-8";
		res.writeHead(upstreamRes.status, {
			"Content-Type": contentType,
			"Cache-Control": "no-store",
			...corsHeaders({ "X-BSB-Data-Source": "upstream-proxy" }),
		});
		res.end(isHead ? undefined : respBuf);
		return upstreamRes.status;
	}

	async function handlePostSkipSegments(req, res, url, bodyBuf) {
		if (!isUpstreamBlocked()) {
			try {
				const status = await proxyUpstreamRequest(req, res, url, "POST", bodyBuf, false);
				if (status >= 200 && status < 300) {
					try {
						const parsed = bodyBuf.length > 0 ? JSON.parse(bodyBuf.toString("utf8")) : {};
						const vid = parsed.videoID || url.searchParams.get("videoID");
						if (vid) {
							scheduleBackgroundRefresh("skipSegments", videoPrefix4(vid));
						}
					} catch {
						// ignore
					}
				}
				return;
			} catch {
				// Fall through to survival writes
			}
		}

		if (!survivalWrites) {
			return sendJson(res, 503, {
				ok: false,
				error: "mirror_read_only_offline",
			});
		}

		let body = {};
		if (bodyBuf.length > 0) {
			try {
				body = JSON.parse(bodyBuf.toString("utf8"));
			} catch {
				return sendText(res, 400, "Invalid JSON body.");
			}
		}

		const videoID = String(body.videoID || url.searchParams.get("videoID") || "").trim();
		const cid = String(body.cid || url.searchParams.get("cid") || "");
		const userID = String(body.userID || url.searchParams.get("userID") || "");
		const videoDuration =
			Number(body.videoDuration ?? url.searchParams.get("videoDuration") ?? 0) || 0;

		let rawSegments = Array.isArray(body.segments) ? body.segments : null;
		if (!rawSegments && url.searchParams.has("startTime") && url.searchParams.has("endTime")) {
			rawSegments = [
				{
					segment: [
						Number(url.searchParams.get("startTime")),
						Number(url.searchParams.get("endTime")),
					],
					category: url.searchParams.get("category") || "sponsor",
					actionType: url.searchParams.get("actionType") || "skip",
					description: url.searchParams.get("description") || "",
				},
			];
		}

		if (!videoID || !Array.isArray(rawSegments) || rawSegments.length === 0) {
			return sendText(res, 400, "Invalid submission payload.");
		}

		const created = [];
		const prefix4 = videoPrefix4(videoID);
		for (const item of rawSegments) {
			if (!item || !Array.isArray(item.segment) || item.segment.length !== 2) {
				return sendText(res, 400, "Invalid segment tuple.");
			}
			const startTime = Number(item.segment[0]);
			const endTime = Number(item.segment[1]);
			const category = String(item.category || "").trim();
			const actionType = String(item.actionType || "skip").trim();
			if (
				!Number.isFinite(startTime) ||
				!Number.isFinite(endTime) ||
				startTime < 0 ||
				endTime < startTime ||
				!category
			) {
				return sendText(res, 400, "Invalid segment bounds or category.");
			}

			const uuid = generateSegmentUuid();
			db.insertLocalSegment({
				uuid,
				prefix: prefix4,
				videoID,
				cid,
				category,
				actionType,
				startTime,
				endTime,
				videoDuration,
				locked: 0,
				votes: 0,
				description: String(item.description || ""),
				userID: userID ? sha256Hex(userID) : "",
				timeSubmitted: Date.now(),
			});
			created.push({
				UUID: uuid,
				category,
				segment: [startTime, endTime],
			});
		}

		return sendJson(res, 200, created, {
			"X-BSB-Data-Source": "local-survival",
		});
	}

	async function handleVote(req, res, url, method, bodyBuf, isHead) {
		if (!isUpstreamBlocked()) {
			try {
				await proxyUpstreamRequest(req, res, url, method, bodyBuf, isHead);
				return;
			} catch {
				// Fall through to survival vote
			}
		}

		if (!survivalWrites) {
			return sendJson(
				res,
				503,
				{ ok: false, error: "mirror_read_only_offline" },
				{},
				isHead,
			);
		}

		let body = {};
		if (bodyBuf.length > 0) {
			try {
				body = JSON.parse(bodyBuf.toString("utf8"));
			} catch {
				body = {};
			}
		}
		const uuid = String(body.UUID || url.searchParams.get("UUID") || "").trim();
		const voteType = Number(body.type ?? url.searchParams.get("type"));
		if (!uuid || ![0, 1, 20].includes(voteType)) {
			return sendText(res, 400, "Invalid vote parameters.", {}, isHead);
		}

		db.applyLocalVote(uuid, voteType);
		return sendText(
			res,
			200,
			"OK",
			{ "X-BSB-Data-Source": "local-survival" },
			isHead,
		);
	}

	async function handleViewed(req, res, url, method, bodyBuf, isHead) {
		if (!isUpstreamBlocked()) {
			try {
				await proxyUpstreamRequest(req, res, url, method, bodyBuf, isHead);
				return;
			} catch {
				// Best-effort telemetry in survival mode
			}
		}
		return sendText(
			res,
			200,
			"OK",
			{ "X-BSB-Data-Source": "local-survival" },
			isHead,
		);
	}

	function buildStatusPayload() {
		const stats = db.getStats();
		const mem = process.memoryUsage();
		const skipCount = stats.endpoints.skipSegments?.prefixes || 0;
		return {
			uptime: process.uptime(),
			role: "mirror",
			db: 47,
			startTime,
			loadavg: os.loadavg().slice(1),
			// 欄位與型別保持不變，隱藏時僅替換數值
			hostname: statusExposeDetails ? os.hostname() : "",
			upstreamConfigured: hasUpstream,
			upstreamPrimary: statusExposeDetails ? upstreamPrimary || null : null,
			upstreamHealthy: isUpstreamHealthy(),
			survivalMode: isSurvivalMode(),
			serveStrategy,
			survivalWrites,
			circuitBreaker: {
				...breaker,
				// 錯誤原文可能含上游 URL、網域或 IP，隱藏時改為固定字串（null 保持 null）
				lastError:
					statusExposeDetails || breaker.lastError === null
						? breaker.lastError
						: "upstream_error",
			},
			sync: {
				skipSegmentsSynced: skipCount,
				skipSegmentsTotal: 65536,
				skipSegmentsCoveragePct: Number(((skipCount / 65536) * 100).toFixed(2)),
				videoLabelsSynced: stats.endpoints.videoLabels?.prefixes || 0,
				lockCategoriesSynced: stats.endpoints.lockCategories?.prefixes || 0,
				portVideoSynced: stats.endpoints.portVideo?.prefixes || 0,
				sync200Count: Number(stats.meta.sync_200_count || 0),
				sync304Count: Number(stats.meta.sync_304_count || 0),
				lastFullSyncAt: stats.meta.last_full_sync_at
					? Number(stats.meta.last_full_sync_at)
					: null,
				worker: syncer.getStatus(),
			},
			localSegments: stats.localSegments,
			kvEntries: stats.kvEntries,
			memoryRssMB: Number((mem.rss / (1024 * 1024)).toFixed(2)),
			dbSizeMB: Number((stats.dbBytes / (1024 * 1024)).toFixed(2)),
			walSizeMB: Number((stats.walBytes / (1024 * 1024)).toFixed(2)),
		};
	}

	async function handleRequest(req, res) {
		const method = (req.method || "GET").toUpperCase();
		const isHead = method === "HEAD";

		if (method === "OPTIONS") {
			res.writeHead(204, corsHeaders());
			res.end();
			return;
		}

		const url = new URL(req.url || "/", `http://${req.headers.host || "localhost"}`);
		const pathname = url.pathname;

		if ((method === "GET" || isHead) && pathname === "/api/ready") {
			if (db.healthCheck()) {
				return sendText(
					res,
					200,
					"OK",
					{ "X-BSB-Data-Source": "local-sqlite" },
					isHead,
				);
			}
			return sendText(res, 503, "DB unavailable", {}, isHead);
		}

		if ((method === "GET" || isHead) && pathname === "/api/capabilities") {
			const survival = isSurvivalMode();
			return sendJson(
				res,
				200,
				{
					apiVersion: 1,
					role: "mirror",
					readOnly: survival && !survivalWrites,
					writePolicy: survival
						? survivalWrites
							? "local-survival"
							: "disabled"
						: "upstream-proxy",
					dataSource: hasUpstream ? "mirror" : "local",
					upstreamConfigured: hasUpstream,
					upstreamHealthy: !survival,
					survivalMode: survival,
					cidReplacement: {
						reporting: false,
						endpoint: "/api/cidReplacement",
						requiresVIP: true,
						singlePartOnly: true,
					},
					contentLabels: {
						enabled: true,
						categoriesEndpoint: "/api/contentLabels/categories",
						labelEndpoint: "/api/contentLabels",
						feedEndpoint: "/api/contentLabels/list",
						voteEndpoint: "/api/contentLabels/vote",
					},
				},
				{ "X-BSB-Data-Source": "mirror-capabilities" },
				isHead,
			);
		}

		if (
			(method === "GET" || isHead) &&
			(pathname === "/api/status" || pathname.startsWith("/api/status/"))
		) {
			const statusObj = buildStatusPayload();
			const field = pathname.slice("/api/status/".length);
			if (field && Object.prototype.hasOwnProperty.call(statusObj, field)) {
				const value = statusObj[field];
				if (field === "uptime") {
					return sendText(
						res,
						200,
						Number(value).toFixed(3),
						{ "X-BSB-Data-Source": "mirror-status" },
						isHead,
					);
				}
				if (value === null || typeof value !== "object") {
					return sendText(
						res,
						200,
						JSON.stringify(value),
						{ "X-BSB-Data-Source": "mirror-status" },
						isHead,
					);
				}
				return sendJson(
					res,
					200,
					value,
					{ "X-BSB-Data-Source": "mirror-status" },
					isHead,
				);
			}
			return sendJson(
				res,
				200,
				statusObj,
				{ "X-BSB-Data-Source": "mirror-status" },
				isHead,
			);
		}

		if (
			(method === "GET" || isHead) &&
			(pathname === "/" || pathname === "/mirror" || pathname === "/mirror/")
		) {
			return sendJson(
				res,
				200,
				{
					service: "BilibiliSponsorBlock Standalone VPS Mirror",
					...buildStatusPayload(),
				},
				{ "X-BSB-Data-Source": "mirror-status" },
				isHead,
			);
		}

		if (method === "GET" || isHead) {
			if (pathname === "/api/skipSegments") {
				return handleSkipSegmentsGet(req, res, url, null, isHead);
			}
			if (pathname.startsWith("/api/skipSegments/")) {
				return handleSkipSegmentsGet(
					req,
					res,
					url,
					pathname.slice("/api/skipSegments/".length),
					isHead,
				);
			}

			for (const ep of ["videoLabels", "lockCategories", "portVideo"]) {
				if (pathname === `/api/${ep}`) {
					return handleSecondaryPrefixGet(req, res, url, ep, null, isHead);
				}
				if (pathname.startsWith(`/api/${ep}/`)) {
					return handleSecondaryPrefixGet(
						req,
						res,
						url,
						ep,
						pathname.slice(`/api/${ep}/`.length),
						isHead,
					);
				}
			}

			if (KV_CACHEABLE_PATHS.has(pathname)) {
				return handleKvGet(req, res, url, isHead);
			}
		}

		let bodyBuf = Buffer.alloc(0);
		if (method !== "GET" && method !== "HEAD") {
			try {
				bodyBuf = await readBodyBuffer(req);
			} catch (err) {
				return sendText(
					res,
					err.statusCode || 413,
					err.message || "Payload too large",
				);
			}
		}

		if (method === "POST" && pathname === "/api/skipSegments") {
			return handlePostSkipSegments(req, res, url, bodyBuf);
		}

		if (
			(method === "GET" || method === "POST") &&
			pathname === "/api/voteOnSponsorTime"
		) {
			return handleVote(req, res, url, method, bodyBuf, isHead);
		}

		if (
			(method === "GET" || method === "POST") &&
			pathname === "/api/viewedVideoSponsorTime"
		) {
			return handleViewed(req, res, url, method, bodyBuf, isHead);
		}

		if (!isUpstreamBlocked()) {
			try {
				await proxyUpstreamRequest(req, res, url, method, bodyBuf, isHead);
				return;
			} catch {
				// Fall through to offline fallback
			}
		}

		if ((method === "GET" || isHead) && pathname === "/api/segmentInfo") {
			let uuids = [];
			try {
				if (url.searchParams.has("UUIDs")) {
					uuids = JSON.parse(url.searchParams.get("UUIDs"));
				} else {
					uuids = url.searchParams.getAll("UUID");
				}
			} catch {
				return sendText(res, 400, "Invalid UUIDs parameter.", {}, isHead);
			}
			const found = uuids
				.map((u) => db.getLocalSegmentByUuid(u))
				.filter(Boolean)
				.map((row) => ({
					videoID: row.video_id,
					cid: row.cid,
					startTime: row.start_time,
					endTime: row.end_time,
					votes: row.votes,
					locked: row.locked,
					UUID: row.uuid,
					userID: row.user_id,
					timeSubmitted: row.time_submitted,
					category: row.category,
					actionType: row.action_type,
					videoDuration: row.video_duration,
					description: row.description,
				}));
			if (found.length > 0) {
				return sendJson(
					res,
					200,
					found,
					{ "X-BSB-Data-Source": "local-survival" },
					isHead,
				);
			}
		}

		return sendJson(
			res,
			503,
			{
				ok: false,
				error: "upstream_offline",
				survivalMode: true,
			},
			{ "X-BSB-Data-Source": "local-survival" },
			isHead,
		);
	}

	const server = http.createServer((req, res) => {
		handleRequest(req, res).catch((err) => {
			logger.error?.(`[server] Unhandled error: ${err?.stack || err}`);
			if (!res.headersSent) {
				sendJson(res, 500, { ok: false, error: "internal_error" });
			} else {
				res.end();
			}
		});
	});

	server.keepAliveTimeout = 65_000;
	server.headersTimeout = 66_000;

	async function start() {
		await new Promise((resolve, reject) => {
			server.once("error", reject);
			server.listen(port, host, () => {
				server.off("error", reject);
				resolve();
			});
		});
		if (syncEnabled && hasUpstream) {
			syncer.start();
		} else if (!hasUpstream) {
			logger.info?.(
				"[bsb-mirror] No UPSTREAM_PRIMARY configured; running in standalone local-only mode.",
			);
		}
		return server.address();
	}

	async function close() {
		clearInterval(probeTimer);
		await syncer.stop();
		await new Promise((resolve) => {
			server.close(() => resolve());
		});
		db.close();
	}

	return {
		server,
		db,
		syncer,
		start,
		close,
		getState: () => ({
			isUpstreamHealthy: isUpstreamHealthy(),
			isSurvivalMode: isSurvivalMode(),
			breaker: { ...breaker },
		}),
	};
}

const isCliEntry =
	process.argv[1] &&
	import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;

if (isCliEntry) {
	const instance = createMirrorServer();
	const addr = await instance.start();
	console.log(
		`[bsb-mirror] Listening on http://${addr.address}:${addr.port} (db=${instance.db.dbPath})`,
	);

	let shuttingDown = false;
	const shutdown = async (signal) => {
		if (shuttingDown) return;
		shuttingDown = true;
		console.log(`[bsb-mirror] Received ${signal}, shutting down...`);
		await instance.close();
		process.exit(0);
	};
	process.on("SIGINT", () => shutdown("SIGINT"));
	process.on("SIGTERM", () => shutdown("SIGTERM"));
}
