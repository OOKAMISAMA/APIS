/**
 * Pure frontend attachment classification, Paste-to-File conversion, and log
 * metadata formatting helpers.
 *
 * Kept free of Vite `@/` runtime imports so `node --import ./src/test-utils/tsxLoader.mjs --test`
 * can execute unit tests directly.
 */

import type { MessageAttachment } from "@/lib/api";

export type AttachmentKind = "image" | "text_log";
export type AllowedStaticImageMIME = "image/png" | "image/jpeg" | "image/webp";

/** 10 MiB: server default max single log file size (matches DefaultMaxLogBytes). */
export const MAX_LOG_FILE_BYTES = 10 * 1024 * 1024;

/** Paste-to-File thresholds (docs/designs/design-workbench-log-attachments.md §8.1). */
export const PASTE_TO_FILE_CHAR_THRESHOLD = 4000;
export const PASTE_TO_FILE_LINE_THRESHOLD = 80;

export const ALLOWED_STATIC_IMAGE_MIMES: ReadonlySet<AllowedStaticImageMIME> =
  new Set(["image/png", "image/jpeg", "image/webp"]);

export const LOG_FILE_EXTENSIONS: ReadonlySet<string> = new Set([
  ".log",
  ".txt",
  ".out",
  ".err",
  ".json",
  ".jsonl",
  ".ndjson",
  ".yaml",
  ".yml",
  ".conf",
  ".cfg",
  ".ini",
  ".xml",
  ".csv",
  ".tsv",
  ".sql",
  ".sh",
  ".bash",
  ".zsh",
  ".trace",
  ".md",
  ".properties",
  ".toml",
  ".env",
  ".service",
  ".socket",
  ".timer",
  ".syslog",
  ".dmesg",
  ".stack",
  ".dump",
  ".diff",
  ".patch",
]);

const IMAGE_EXTENSIONS: ReadonlySet<string> = new Set([
  ".png",
  ".jpg",
  ".jpeg",
  ".webp",
  ".svg",
  ".svgz",
  ".gif",
  ".bmp",
  ".ico",
  ".tif",
  ".tiff",
  ".avif",
  ".heic",
  ".heif",
]);

const BLOCKED_BINARY_EXTENSIONS: ReadonlySet<string> = new Set([
  ".zip",
  ".tar",
  ".gz",
  ".tgz",
  ".bz2",
  ".xz",
  ".7z",
  ".rar",
  ".zst",
  ".lz4",
  ".pdf",
  ".doc",
  ".docx",
  ".xls",
  ".xlsx",
  ".ppt",
  ".pptx",
  ".odt",
  ".ods",
  ".odp",
  ".exe",
  ".dll",
  ".so",
  ".dylib",
  ".bin",
  ".elf",
  ".o",
  ".a",
  ".class",
  ".jar",
  ".war",
  ".ear",
  ".wasm",
  ".pyc",
  ".pyo",
  ".mp3",
  ".mp4",
  ".mov",
  ".avi",
  ".mkv",
  ".webm",
  ".wav",
  ".flac",
  ".ogg",
  ".iso",
  ".dmg",
  ".pkg",
  ".deb",
  ".rpm",
  ".apk",
  ".msi",
  ".sqlite",
  ".sqlite3",
  ".db",
  ".woff",
  ".woff2",
  ".ttf",
  ".otf",
  ".eot",
]);

const ALLOWED_TEXT_MIME_EXACT: ReadonlySet<string> = new Set([
  "application/json",
  "application/ld+json",
  "application/x-ndjson",
  "application/jsonl",
  "application/xml",
  "application/yaml",
  "application/x-yaml",
  "application/toml",
  "application/x-sh",
  "application/x-shellscript",
  "application/sql",
  "application/javascript",
  "application/x-javascript",
  "application/ecmascript",
  "application/csv",
]);

const BLOCKED_BINARY_MIME_EXACT: ReadonlySet<string> = new Set([
  "application/pdf",
  "application/zip",
  "application/x-zip-compressed",
  "application/gzip",
  "application/x-gzip",
  "application/x-tar",
  "application/x-bzip2",
  "application/x-xz",
  "application/x-7z-compressed",
  "application/x-rar-compressed",
  "application/vnd.rar",
  "application/msword",
  "application/vnd.ms-excel",
  "application/vnd.ms-powerpoint",
  "application/java-archive",
  "application/wasm",
  "application/x-msdownload",
  "application/x-dosexec",
  "application/x-elf",
  "application/x-sharedlib",
]);

export const LOG_FILE_ACCEPT =
  ".log,.txt,.out,.err,.json,.jsonl,.yaml,.yml,.conf,.ini,.xml,.csv,.sql,.sh,.trace,.md,text/plain";

export const UNIFIED_ATTACHMENT_ACCEPT = `image/png,image/jpeg,image/webp,${LOG_FILE_ACCEPT}`;

export function getAttachmentFileAccept(supportsVision: boolean): string {
  return supportsVision ? UNIFIED_ATTACHMENT_ACCEPT : LOG_FILE_ACCEPT;
}

export type AttachmentRejectionCode =
  | "unsupported_image"
  | "unsupported_type"
  | "log_too_large"
  | "empty_file";

export type FileClassificationResult =
  | {
      kind: "image";
      mimeType: AllowedStaticImageMIME;
    }
  | {
      kind: "text_log";
      mimeType: string;
    }
  | {
      kind: "rejected";
      code: AttachmentRejectionCode;
      reason: string;
    };

export interface FileLikeMetadata {
  name?: string;
  type?: string;
  size?: number;
}

function normalizeMime(rawMime?: string): string {
  const base = (rawMime || "").split(";")[0]?.trim().toLowerCase() ?? "";
  if (base === "image/jpg") return "image/jpeg";
  return base;
}

/**
 * Extracts the lower-cased filename extension (including leading dot),
 * treating pure dotfiles like `.env` as `.env` while returning `""` for
 * extensionless Linux ops files such as `syslog`, `messages`, `dmesg`.
 */
export function extractFileExtension(filename?: string): string {
  const trimmed = (filename || "").trim();
  if (!trimmed) return "";
  const slashIdx = Math.max(trimmed.lastIndexOf("/"), trimmed.lastIndexOf("\\"));
  const base = slashIdx >= 0 ? trimmed.slice(slashIdx + 1) : trimmed;
  if (!base || base === "." || base === "..") return "";
  const dotIdx = base.lastIndexOf(".");
  if (dotIdx < 0) return "";
  if (dotIdx === 0) {
    // Dotfiles like `.env` or `.bashrc`
    const ext = base.toLowerCase();
    return ext.length <= 16 ? ext : "";
  }
  const ext = base.slice(dotIdx).toLowerCase();
  // Numeric suffixes like `messages.1` or `app.log.20261228` are rotated logs, not binary extensions
  if (/^\.\d+$/.test(ext)) {
    return ".log";
  }
  return ext;
}

function inferImageMimeFromExtension(ext: string): string {
  switch (ext) {
    case ".png":
      return "image/png";
    case ".jpg":
    case ".jpeg":
      return "image/jpeg";
    case ".webp":
      return "image/webp";
    case ".svg":
    case ".svgz":
      return "image/svg+xml";
    case ".gif":
      return "image/gif";
    case ".bmp":
      return "image/bmp";
    case ".ico":
      return "image/x-icon";
    case ".tif":
    case ".tiff":
      return "image/tiff";
    case ".avif":
      return "image/avif";
    case ".heic":
    case ".heif":
      return "image/heic";
    default:
      return "";
  }
}

function isBlockedBinaryMime(mime: string): boolean {
  if (!mime) return false;
  if (BLOCKED_BINARY_MIME_EXACT.has(mime)) return true;
  if (
    mime.startsWith("audio/") ||
    mime.startsWith("video/") ||
    mime.startsWith("font/") ||
    mime.startsWith("application/vnd.openxmlformats-officedocument.") ||
    mime.startsWith("application/vnd.oasis.opendocument.")
  ) {
    return true;
  }
  return false;
}

function isAllowedTextMime(mime: string): boolean {
  if (!mime) return false;
  if (mime.startsWith("text/")) return true;
  return ALLOWED_TEXT_MIME_EXACT.has(mime);
}

/**
 * Classifies a selected/dropped/pasted file into:
 * - `"image"` (static PNG/JPEG/WebP — proceeds to vision check + Canvas preflight)
 * - `"text_log"` (plain text logs/configs including extensionless Linux logs, <= 10 MiB)
 * - `"rejected"` (SVG/GIF, binary/archive/office docs, empty files, or logs > 10 MiB)
 */
export function classifyAttachmentFile(
  file: FileLikeMetadata
): FileClassificationResult {
  const mime = normalizeMime(file.type);
  const ext = extractFileExtension(file.name);
  const hasImageMime = mime.startsWith("image/");
  const hasImageExt = ext !== "" && IMAGE_EXTENSIONS.has(ext);

  // 1. Image candidates (strictly aligned with backend isImageUploadCandidate)
  if (hasImageMime || hasImageExt) {
    const resolvedImageMime =
      mime && mime !== "application/octet-stream"
        ? mime
        : inferImageMimeFromExtension(ext);

    if (resolvedImageMime === "image/svg+xml" || ext === ".svg" || ext === ".svgz") {
      return {
        kind: "rejected",
        code: "unsupported_image",
        reason: "出于安全原因不支持 SVG 格式，请上传 PNG、JPEG 或静态 WebP 截图",
      };
    }
    if (resolvedImageMime === "image/gif" || ext === ".gif") {
      return {
        kind: "rejected",
        code: "unsupported_image",
        reason: "暂不支持 GIF 动图，请上传静态 PNG、JPEG 或 WebP 截图",
      };
    }
    if (
      ALLOWED_STATIC_IMAGE_MIMES.has(resolvedImageMime as AllowedStaticImageMIME)
    ) {
      return {
        kind: "image",
        mimeType: resolvedImageMime as AllowedStaticImageMIME,
      };
    }
    return {
      kind: "rejected",
      code: "unsupported_image",
      reason: "仅支持静态 PNG、JPEG、WebP 格式图片（不支持 SVG、GIF 等格式）",
    };
  }

  // 2. Reject known binary, archive, and office document formats
  if (
    (ext !== "" && BLOCKED_BINARY_EXTENSIONS.has(ext)) ||
    isBlockedBinaryMime(mime)
  ) {
    return {
      kind: "rejected",
      code: "unsupported_type",
      reason:
        "不支持压缩包、二进制或办公文档格式，仅支持静态图片或纯文本日志/配置文件",
    };
  }

  // 3. Evaluate text_log eligibility (known log/config extensions, extensionless ops logs, or text MIME)
  const isKnownLogExt = ext !== "" && LOG_FILE_EXTENSIONS.has(ext);
  const isExtensionless = ext === "";
  const hasTextMime = isAllowedTextMime(mime);
  const isGenericOrEmptyMime =
    mime === "" || mime === "application/octet-stream";

  if (isKnownLogExt || hasTextMime || (isExtensionless && isGenericOrEmptyMime)) {
    if (typeof file.size === "number") {
      if (file.size <= 0) {
        return {
          kind: "rejected",
          code: "empty_file",
          reason: "文件内容为空，无法上传",
        };
      }
      if (file.size > MAX_LOG_FILE_BYTES) {
        return {
          kind: "rejected",
          code: "log_too_large",
          reason:
            "单个日志文件超过 10 MiB 上限，请截取关键时间段或报错片段后再上传",
        };
      }
    }
    return {
      kind: "text_log",
      mimeType: hasTextMime ? mime : "text/plain",
    };
  }

  return {
    kind: "rejected",
    code: "unsupported_type",
    reason:
      "不支持的文件类型，请上传 PNG/JPEG/WebP 截图或常见纯文本日志/配置文件（如 .log/.txt/.json/.yaml/.conf 或无后缀系统日志）",
  };
}

/**
 * Counts logical lines in a pasted text string (CRLF / CR normalized to LF).
 */
export function countTextLines(text: string): number {
  if (!text) return 0;
  const normalized = text.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  let count = 1;
  for (let i = 0; i < normalized.length; i += 1) {
    if (normalized.charCodeAt(i) === 10) {
      count += 1;
    }
  }
  return count;
}

/**
 * Returns true when pasted plain text exceeds the Paste-to-File threshold
 * (> 4000 characters OR > 80 lines) and should be converted to a `.log` draft.
 */
export function shouldConvertPasteToLogFile(text: string): boolean {
  if (!text) return false;
  if (text.length > PASTE_TO_FILE_CHAR_THRESHOLD) {
    return true;
  }
  return countTextLines(text) > PASTE_TO_FILE_LINE_THRESHOLD;
}

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

/**
 * Generates a deterministic timestamped virtual log filename `pasted-YYYYMMDD-HHmmss.log`.
 */
export function formatPastedLogFilename(now: Date = new Date()): string {
  const y = now.getFullYear();
  const m = pad2(now.getMonth() + 1);
  const d = pad2(now.getDate());
  const hh = pad2(now.getHours());
  const mm = pad2(now.getMinutes());
  const ss = pad2(now.getSeconds());
  return `pasted-${y}${m}${d}-${hh}${mm}${ss}.log`;
}

/**
 * Wraps long pasted text into a virtual `File` ready for `uploadSessionAttachment`.
 */
export function createPastedLogFile(
  text: string,
  now: Date = new Date()
): File {
  const filename = formatPastedLogFilename(now);
  return new File([text], filename, {
    type: "text/plain; charset=utf-8",
    lastModified: now.getTime(),
  });
}

/**
 * Extracts all pasted files (images and log/text files) from a clipboard event.
 */
export function extractClipboardFiles(
  clipboardData: DataTransfer | null | undefined
): File[] {
  if (!clipboardData) return [];
  const files: File[] = [];
  if (clipboardData.items && clipboardData.items.length > 0) {
    for (let i = 0; i < clipboardData.items.length; i += 1) {
      const item = clipboardData.items[i];
      if (item.kind !== "file") continue;
      const file = item.getAsFile();
      if (!file) continue;
      if (item.type.startsWith("image/") && !file.name) {
        const ext = item.type.split("/")[1]?.replace("jpeg", "jpg") || "png";
        files.push(
          new File([file], `screenshot-${Date.now()}-${i + 1}.${ext}`, {
            type: file.type,
          })
        );
      } else {
        files.push(file);
      }
    }
  }
  if (
    files.length === 0 &&
    clipboardData.files &&
    clipboardData.files.length > 0
  ) {
    for (let i = 0; i < clipboardData.files.length; i += 1) {
      files.push(clipboardData.files[i]);
    }
  }
  return files;
}

/**
 * Returns true if a `MessageAttachment` represents a text log rather than an image.
 */
export function isLogAttachment(
  att: Pick<MessageAttachment, "kind" | "mime_type"> | null | undefined
): boolean {
  if (!att) return false;
  if (att.kind === "text_log") return true;
  if (att.kind === "image") return false;
  return (att.mime_type || "").trim().toLowerCase().startsWith("text/");
}

/**
 * Formats non-UTF-8 source encoding conversion badge text (e.g. `GB18030→UTF-8`).
 * Returns `null` when the original file was already UTF-8 or unknown.
 */
export function formatLogEncodingBadge(encoding?: string): string | null {
  const trimmed = (encoding || "").trim();
  if (!trimmed) return null;
  const lower = trimmed.toLowerCase();
  if (lower === "utf-8" || lower === "utf8" || lower === "ascii") {
    return null;
  }
  return `${trimmed.toUpperCase()}→UTF-8`;
}
