/**
 * M365 Copilot2API Image Generation Extension for Pi
 *
 * Registers `m365_generate_image` to generate images via the local M365-Copilot2API
 * `/v1/images/generations` endpoint and write PNG/JPEG/WebP bytes directly to disk
 * inside the current workspace, returning compact JSON metadata (zero base64 bloat).
 */

import { access, mkdir, readFile, realpath, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import path from "node:path";
import { Type } from "@earendil-works/pi-ai";
import { defineTool, type ExtensionAPI } from "@earendil-works/pi-coding-agent";

const DEFAULT_GATEWAY_URL = "http://127.0.0.1:4141/v1";
const MAGPIE_PROXY_URL = "http://127.0.0.1:3425/v1";
const DEFAULT_TIMEOUT_MS = 240_000;
const ALLOWED_MODELS = new Set(["flux-3", "flux-4"]);

type GatewayConfig = {
	baseUrl: string;
	apiKey: string;
	isMagpieProxy: boolean;
};

type ImageHeaderInfo = {
	format: "png" | "jpeg" | "webp";
	width: number | null;
	height: number | null;
};

async function fileExists(target: string): Promise<boolean> {
	try {
		await access(target);
		return true;
	} catch {
		return false;
	}
}

async function resolveGatewayConfig(): Promise<GatewayConfig> {
	const envUrl = (process.env.M365_GATEWAY_URL ?? "").trim();
	const envKey = (process.env.M365_GATEWAY_API_KEY ?? "").trim();
	if (envUrl || envKey) {
		return {
			baseUrl: (envUrl || DEFAULT_GATEWAY_URL).replace(/\/+$/, ""),
			apiKey: envKey,
			isMagpieProxy: false,
		};
	}

	const providersPath = path.join(homedir(), ".config", "magpie", "providers.json");
	try {
		const raw = await readFile(providersPath, "utf8");
		const parsed = JSON.parse(raw) as { providers?: Array<Record<string, unknown>> };
		if (Array.isArray(parsed?.providers)) {
			const entry = parsed.providers.find((item) => {
				if (!item || typeof item !== "object") return false;
				const id = String(item.id ?? "").toLowerCase();
				const chat = String(item.chat ?? item.responses ?? item.baseUrl ?? item.base_url ?? "");
				return id === "copilot-365" || chat.includes(":4141");
			});
			if (entry) {
				const rawUrl = String(entry.chat ?? entry.responses ?? entry.baseUrl ?? entry.base_url ?? DEFAULT_GATEWAY_URL).trim();
				const apiKey = String(entry.key ?? entry.apiKey ?? entry.api_key ?? "").trim();
				return {
					baseUrl: (rawUrl || DEFAULT_GATEWAY_URL).replace(/\/+$/, ""),
					apiKey,
					isMagpieProxy: false,
				};
			}
		}
	} catch {
		// Fall through to default local gateway URL without leaking local paths or secrets.
	}

	return {
		baseUrl: DEFAULT_GATEWAY_URL,
		apiKey: "",
		isMagpieProxy: false,
	};
}

async function resolveCanonicalAncestor(targetPath: string): Promise<string> {
	const parts: string[] = [];
	let current = targetPath;
	while (true) {
		try {
			const real = await realpath(current);
			return parts.length > 0 ? path.join(real, ...parts.reverse()) : real;
		} catch {
			const parent = path.dirname(current);
			if (parent === current) {
				return targetPath;
			}
			parts.push(path.basename(current));
			current = parent;
		}
	}
}

async function resolveSafeOutputPath(baseDir: string, outputPath: string, allowOutsideWorkspace: boolean): Promise<string> {
	const trimmed = outputPath.trim();
	if (!trimmed || trimmed.includes("\0")) {
		throw new Error("output_path must be a non-empty file path");
	}
	const resolvedBase = path.resolve(baseDir);
	const resolvedTarget = path.resolve(resolvedBase, trimmed);

	if (!allowOutsideWorkspace) {
		const realBase = await resolveCanonicalAncestor(resolvedBase);
		const canonicalTarget = await resolveCanonicalAncestor(resolvedTarget);
		const rel = path.relative(realBase, canonicalTarget);
		if (!rel || rel === "." || rel.startsWith("..") || path.isAbsolute(rel)) {
			throw new Error(
				`output_path "${outputPath}" resolves outside the current workspace (${resolvedBase}). Pass a workspace-relative path or set allow_outside_workspace=true explicitly.`,
			);
		}
	}

	return resolvedTarget;
}

function inspectImageHeader(buf: Buffer): ImageHeaderInfo | null {
	// PNG: 89 50 4E 47 0D 0A 1A 0A, IHDR width/height at offset 16..23
	if (
		buf.length >= 24 &&
		buf[0] === 0x89 &&
		buf[1] === 0x50 &&
		buf[2] === 0x4e &&
		buf[3] === 0x47 &&
		buf[4] === 0x0d &&
		buf[5] === 0x0a &&
		buf[6] === 0x1a &&
		buf[7] === 0x0a
	) {
		return {
			format: "png",
			width: buf.readUInt32BE(16),
			height: buf.readUInt32BE(20),
		};
	}

	// JPEG: FF D8 FF ... SOFn markers
	if (buf.length >= 4 && buf[0] === 0xff && buf[1] === 0xd8 && buf[2] === 0xff) {
		let offset = 2;
		while (offset + 4 < buf.length) {
			if (buf[offset] !== 0xff) {
				offset++;
				continue;
			}
			let marker = buf[offset + 1];
			while (marker === 0xff && offset + 2 < buf.length) {
				offset++;
				marker = buf[offset + 1];
			}
			if (marker === 0xd9 || marker === 0xda) break;
			if (offset + 4 > buf.length) break;
			const segmentLength = buf.readUInt16BE(offset + 2);
			if (segmentLength < 2 || offset + 2 + segmentLength > buf.length) break;
			const isSOF =
				(marker >= 0xc0 && marker <= 0xc3) ||
				(marker >= 0xc5 && marker <= 0xc7) ||
				(marker >= 0xc9 && marker <= 0xcb) ||
				(marker >= 0xcd && marker <= 0xcf);
			if (isSOF && offset + 9 <= buf.length) {
				return {
					format: "jpeg",
					height: buf.readUInt16BE(offset + 5),
					width: buf.readUInt16BE(offset + 7),
				};
			}
			offset += 2 + segmentLength;
		}
		return { format: "jpeg", width: null, height: null };
	}

	// WebP: RIFF....WEBP
	if (buf.length >= 30 && buf.toString("ascii", 0, 4) === "RIFF" && buf.toString("ascii", 8, 12) === "WEBP") {
		const chunk = buf.toString("ascii", 12, 16);
		if (chunk === "VP8X" && buf.length >= 30) {
			const width = 1 + (buf[24] | (buf[25] << 8) | (buf[26] << 16));
			const height = 1 + (buf[27] | (buf[28] << 8) | (buf[29] << 16));
			return { format: "webp", width, height };
		}
		if (chunk === "VP8 " && buf.length >= 30 && buf[23] === 0x9d && buf[24] === 0x01 && buf[25] === 0x2a) {
			const width = buf.readUInt16LE(26) & 0x3fff;
			const height = buf.readUInt16LE(28) & 0x3fff;
			return { format: "webp", width, height };
		}
		if (chunk === "VP8L" && buf.length >= 25 && buf[20] === 0x2f) {
			const bits = buf.readUInt32LE(21);
			const width = (bits & 0x3fff) + 1;
			const height = ((bits >> 14) & 0x3fff) + 1;
			return { format: "webp", width, height };
		}
		return { format: "webp", width: null, height: null };
	}

	return null;
}

function buildAbortSignal(parentSignal: AbortSignal | undefined, timeoutMs: number): AbortSignal {
	const timeoutSignal = AbortSignal.timeout(timeoutMs);
	return parentSignal ? AbortSignal.any([parentSignal, timeoutSignal]) : timeoutSignal;
}

async function requestImageGeneration(
	cfg: GatewayConfig,
	payload: { model: string; prompt: string; size: string },
	signal: AbortSignal,
): Promise<Response> {
	const headers: Record<string, string> = {
		"Content-Type": "application/json",
		Accept: "application/json",
	};
	if (cfg.apiKey) {
		headers.Authorization = `Bearer ${cfg.apiKey}`;
	}
	const model = cfg.isMagpieProxy && !payload.model.includes("/") ? `copilot-365/${payload.model}` : payload.model;
	return fetch(`${cfg.baseUrl}/images/generations`, {
		method: "POST",
		headers,
		body: JSON.stringify({
			model,
			prompt: payload.prompt,
			size: payload.size,
			n: 1,
			response_format: "b64_json",
		}),
		signal,
	});
}

function extractErrorMessage(rawText: string, status: number): string {
	try {
		const parsed = JSON.parse(rawText) as { error?: { message?: string; type?: string } };
		if (parsed?.error?.message) {
			const kind = parsed.error.type ? `${parsed.error.type}: ` : "";
			return `HTTP ${status} (${kind}${parsed.error.message})`;
		}
	} catch {
		// ignore JSON parse errors
	}
	const compact = rawText.replace(/\s+/g, " ").trim().slice(0, 240);
	return compact ? `HTTP ${status}: ${compact}` : `HTTP ${status}`;
}

const m365GenerateImageTool = defineTool({
	name: "m365_generate_image",
	label: "M365 Generate Image",
	description:
		"Generate an image using Microsoft 365 Copilot (M365-Copilot2API /v1/images/generations) and save the image file directly into the project workspace. Returns compact metadata (saved_path, bytes, format, dimensions) with zero base64 output.",
	parameters: Type.Object({
		prompt: Type.String({
			description: "Detailed visual description of the image to generate.",
		}),
		output_path: Type.String({
			description: "Workspace-relative file path to write the generated image to, e.g. 'docs/architecture.png'.",
		}),
		size: Type.Optional(
			Type.String({
				description: "Requested image size (default: '1024x1024').",
			}),
		),
		model: Type.Optional(
			Type.String({
				description: "Image generation model: 'flux-4' (default) or 'flux-3'.",
			}),
		),
		allow_outside_workspace: Type.Optional(
			Type.Boolean({
				description: "Set true only when intentionally saving outside the current workspace directory (default: false).",
			}),
		),
	}),

	async execute(_toolCallId, params, signal, _onUpdate, ctx) {
		const startedAt = Date.now();
		const prompt = params.prompt.trim();
		if (!prompt) {
			throw new Error("prompt must not be empty");
		}
		const model = (params.model ?? "flux-4").trim() || "flux-4";
		if (!ALLOWED_MODELS.has(model)) {
			throw new Error(`Unsupported model "${model}". Use "flux-4" or "flux-3".`);
		}
		const size = (params.size ?? "1024x1024").trim() || "1024x1024";
		const allowOutside = Boolean(params.allow_outside_workspace);
		const baseDir = ctx?.cwd ? path.resolve(ctx.cwd) : process.cwd();
		const targetPath = await resolveSafeOutputPath(baseDir, params.output_path, allowOutside);

		let cfg = await resolveGatewayConfig();
		const requestSignal = buildAbortSignal(signal, DEFAULT_TIMEOUT_MS);

		let resp: Response;
		try {
			resp = await requestImageGeneration(cfg, { model, prompt, size }, requestSignal);
		} catch (firstErr) {
			const hasMagpieExt = await fileExists(path.join(homedir(), ".pi", "agent", "extensions", "magpie.ts"));
			if (!cfg.isMagpieProxy && cfg.baseUrl === DEFAULT_GATEWAY_URL && hasMagpieExt && !(signal?.aborted)) {
				cfg = { baseUrl: MAGPIE_PROXY_URL, apiKey: "magpie", isMagpieProxy: true };
				resp = await requestImageGeneration(cfg, { model, prompt, size }, requestSignal);
			} else {
				const reason = firstErr instanceof Error ? firstErr.message : String(firstErr);
				throw new Error(`Failed to reach M365-Copilot2API image endpoint (${cfg.baseUrl}): ${reason}`);
			}
		}

		if (!resp.ok) {
			const errBody = await resp.text().catch(() => "");
			throw new Error(`M365 image generation failed: ${extractErrorMessage(errBody, resp.status)}`);
		}

		const json = (await resp.json()) as {
			data?: Array<{ b64_json?: string; url?: string }>;
		};
		const first = json?.data?.[0];
		if (!first) {
			throw new Error("M365 image generation returned an empty data array");
		}

		let imageBytes: Buffer;
		if (typeof first.b64_json === "string" && first.b64_json.trim() !== "") {
			imageBytes = Buffer.from(first.b64_json.trim(), "base64");
		} else if (typeof first.url === "string" && first.url.trim() !== "") {
			const dlHeaders: Record<string, string> = { Accept: "image/*" };
			if (cfg.apiKey && first.url.startsWith(cfg.baseUrl.replace(/\/v1$/, ""))) {
				dlHeaders.Authorization = `Bearer ${cfg.apiKey}`;
			}
			const dlResp = await fetch(first.url, { headers: dlHeaders, signal: requestSignal });
			if (!dlResp.ok) {
				throw new Error(`Failed to download generated image URL: HTTP ${dlResp.status}`);
			}
			imageBytes = Buffer.from(await dlResp.arrayBuffer());
		} else {
			throw new Error("M365 image generation response contained neither b64_json nor url");
		}

		const info = inspectImageHeader(imageBytes);
		if (!info) {
			throw new Error("Upstream returned bytes that are not a valid PNG, JPEG, or WebP image");
		}

		await mkdir(path.dirname(targetPath), { recursive: true });
		await writeFile(targetPath, imageBytes);

		const elapsedSec = Number(((Date.now() - startedAt) / 1000).toFixed(2));
		const relativePath = allowOutside
			? params.output_path.trim()
			: path.relative(baseDir, targetPath).replaceAll("\\", "/");
		const result = {
			ok: true,
			saved_path: targetPath,
			relative_path: relativePath,
			bytes: imageBytes.length,
			format: info.format,
			width: info.width,
			height: info.height,
			dimensions: info.width && info.height ? `${info.width}x${info.height}` : null,
			model,
			elapsed_sec: elapsedSec,
		};

		return {
			content: [{ type: "text", text: JSON.stringify(result, null, 2) }],
			details: result,
		};
	},
});

export default function (pi: ExtensionAPI) {
	pi.registerTool(m365GenerateImageTool);
}
