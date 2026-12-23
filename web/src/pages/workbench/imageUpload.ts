export type AllowedImageMIME = "image/png" | "image/jpeg" | "image/webp";

export const ALLOWED_IMAGE_MIME_TYPES: ReadonlySet<AllowedImageMIME> = new Set([
  "image/png",
  "image/jpeg",
  "image/webp",
]);

export const IMAGE_FILE_ACCEPT = "image/png,image/jpeg,image/webp";
export const MAX_ATTACHMENTS_PER_MESSAGE = 4;

/** 3.5 MiB: passthrough threshold to keep Base64 payload safely under Anthropic's 5 MB limit. */
export const CLIENT_PASSTHROUGH_MAX_BYTES = Math.round(3.5 * 1024 * 1024);

/** 5 MiB: server hard upload limit. */
export const SERVER_HARD_MAX_BYTES = 5 * 1024 * 1024;

/** 2048px: maximum long-edge pixels before gentle downscaling kicks in. */
export const CLIENT_MAX_EDGE_PX = 2048;

export interface ImageBoxSize {
  width: number;
  height: number;
  aspectRatio: number;
}

export interface ComputeImageBoxOptions {
  maxWidth?: number;
  maxHeight?: number;
  minWidth?: number;
  minHeight?: number;
}

/**
 * Pure zero-CLS geometry calculation for single-image chat bubbles.
 * Computes deterministic width/height strictly from metadata before decode so
 * ScrollSpy and timeline anchors never jump when images finish loading.
 */
export function computeImageBoxSize(
  width: number,
  height: number,
  options?: ComputeImageBoxOptions
): ImageBoxSize {
  const maxWidth = options?.maxWidth ?? 360;
  const maxHeight = options?.maxHeight ?? 280;
  const minWidth = options?.minWidth ?? 80;
  const minHeight = options?.minHeight ?? 80;

  if (
    !Number.isFinite(width) ||
    !Number.isFinite(height) ||
    width <= 0 ||
    height <= 0
  ) {
    const fallbackW = Math.min(maxWidth, Math.max(minWidth, 240));
    const fallbackH = Math.min(maxHeight, Math.max(minHeight, 180));
    return {
      width: fallbackW,
      height: fallbackH,
      aspectRatio: fallbackW / fallbackH,
    };
  }

  let w = width;
  let h = height;

  // Scale down proportionally to fit within maxWidth x maxHeight
  const downScale = Math.min(1, maxWidth / w, maxHeight / h);
  w *= downScale;
  h *= downScale;

  // Scale up tiny icons proportionally when both edges are below minimum
  if (w < minWidth && h < minHeight) {
    const upScale = Math.min(
      Math.max(minWidth / w, minHeight / h),
      maxWidth / w,
      maxHeight / h
    );
    w *= upScale;
    h *= upScale;
  }

  const clampedW = Math.max(minWidth, Math.min(maxWidth, Math.round(w)));
  const clampedH = Math.max(minHeight, Math.min(maxHeight, Math.round(h)));

  return {
    width: clampedW,
    height: clampedH,
    aspectRatio: clampedW / clampedH,
  };
}

export function formatFileSizeBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return "0 B";
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  const kb = bytes / 1024;
  if (kb < 1024) return `${kb >= 100 ? Math.round(kb) : kb.toFixed(1)} KB`;
  const mb = kb / 1024;
  return `${mb.toFixed(2)} MB`;
}

function inferMimeFromFilename(filename?: string): string {
  const lower = (filename || "").trim().toLowerCase();
  if (lower.endsWith(".png")) return "image/png";
  if (lower.endsWith(".jpg") || lower.endsWith(".jpeg")) return "image/jpeg";
  if (lower.endsWith(".webp")) return "image/webp";
  if (lower.endsWith(".svg") || lower.endsWith(".svgz")) return "image/svg+xml";
  if (lower.endsWith(".gif")) return "image/gif";
  if (lower.endsWith(".bmp")) return "image/bmp";
  if (lower.endsWith(".tif") || lower.endsWith(".tiff")) return "image/tiff";
  if (lower.endsWith(".ico")) return "image/x-icon";
  if (lower.endsWith(".heic") || lower.endsWith(".heif")) return "image/heic";
  return "";
}

/**
 * Validates file MIME type against the allowed static image whitelist
 * (image/png, image/jpeg, image/webp), rejecting SVG/GIF and other formats.
 */
export function validateImageFileType(
  rawMimeType: string,
  filename?: string
): { ok: true; mimeType: AllowedImageMIME } | { ok: false; error: string } {
  let normalized = (rawMimeType || "").trim().toLowerCase();
  if (normalized === "image/jpg") {
    normalized = "image/jpeg";
  }
  if (!normalized || normalized === "application/octet-stream") {
    normalized = inferMimeFromFilename(filename);
  }

  if (normalized === "image/svg+xml") {
    return {
      ok: false,
      error: "出于安全原因不支持 SVG 格式，请上传 PNG、JPEG 或静态 WebP 截图",
    };
  }
  if (normalized === "image/gif") {
    return {
      ok: false,
      error: "暂不支持 GIF 动图，请上传静态 PNG、JPEG 或 WebP 截图",
    };
  }
  if (ALLOWED_IMAGE_MIME_TYPES.has(normalized as AllowedImageMIME)) {
    return { ok: true, mimeType: normalized as AllowedImageMIME };
  }
  return {
    ok: false,
    error: "仅支持静态 PNG、JPEG、WebP 格式图片（不支持 SVG、GIF 等格式）",
  };
}

/**
 * Returns true when an image satisfies both the 3.5 MiB size limit and the
 * 2048px long-edge limit, so it should be uploaded untouched to preserve
 * lossless terminal small-font sharpness.
 */
export function shouldPassthroughOriginal(
  sizeBytes: number,
  width: number,
  height: number
): boolean {
  return (
    sizeBytes <= CLIENT_PASSTHROUGH_MAX_BYTES &&
    Math.max(width, height) <= CLIENT_MAX_EDGE_PX
  );
}

/**
 * Proportionally scales width/height so the longest edge is <= maxEdge.
 */
export function computeScaledDimensions(
  width: number,
  height: number,
  maxEdge: number
): { width: number; height: number } {
  const longest = Math.max(width, height);
  if (longest <= maxEdge || longest <= 0) {
    return {
      width: Math.max(1, Math.round(width)),
      height: Math.max(1, Math.round(height)),
    };
  }
  const scale = maxEdge / longest;
  return {
    width: Math.max(1, Math.round(width * scale)),
    height: Math.max(1, Math.round(height * scale)),
  };
}

export interface TranscodeEncodeResult<TPayload = Blob> {
  sizeBytes: number;
  actualMime: string;
  payload: TPayload;
}

export type TranscodeEncoder<TPayload = Blob> = (
  width: number,
  height: number,
  targetMime: AllowedImageMIME,
  quality?: number
) => Promise<TranscodeEncodeResult<TPayload> | null>;

export type TranscodePipelineResult<TPayload = Blob> =
  | {
      ok: true;
      passthrough: true;
      width: number;
      height: number;
      mimeType: AllowedImageMIME;
      sizeBytes: number;
    }
  | {
      ok: true;
      passthrough: false;
      width: number;
      height: number;
      mimeType: AllowedImageMIME;
      sizeBytes: number;
      payload: TPayload;
    }
  | {
      ok: false;
      error: string;
    };

/**
 * Pure deterministic clarity-first downscaling and format fallback pipeline
 * (docs/designs/design-multimodal-vision.md §7.3).
 *
 * Triggered whenever `sizeBytes > 3.5 MiB || max(width, height) > 2048px`:
 * 1. If original is PNG, tries downscaled PNG at <= 2048px first when <= 3.5 MiB.
 * 2. Tries WebP (q=0.90) and strictly validates `actualMime === 'image/webp'`
 *    to prevent browsers without WebP encoding from silently returning a larger PNG.
 * 3. Falls back to JPEG (q=0.90), then deterministic quality/edge steps
 *    (0.85 -> 0.80 -> 1600px -> 1280px).
 * 4. Fails explicitly if the smallest candidate still exceeds the 5 MiB hard cap.
 */
export async function runImageCompressionPipeline<TPayload = Blob>(params: {
  origMime: AllowedImageMIME;
  origWidth: number;
  origHeight: number;
  origSizeBytes: number;
  encode: TranscodeEncoder<TPayload>;
  passthroughMaxBytes?: number;
  hardMaxBytes?: number;
}): Promise<TranscodePipelineResult<TPayload>> {
  const {
    origMime,
    origWidth,
    origHeight,
    origSizeBytes,
    encode,
    passthroughMaxBytes = CLIENT_PASSTHROUGH_MAX_BYTES,
    hardMaxBytes = SERVER_HARD_MAX_BYTES,
  } = params;

  if (
    origSizeBytes <= passthroughMaxBytes &&
    Math.max(origWidth, origHeight) <= CLIENT_MAX_EDGE_PX
  ) {
    return {
      ok: true,
      passthrough: true,
      width: origWidth,
      height: origHeight,
      mimeType: origMime,
      sizeBytes: origSizeBytes,
    };
  }

  const bestState: {
    candidate: {
      width: number;
      height: number;
      mimeType: AllowedImageMIME;
      sizeBytes: number;
      payload: TPayload;
    } | null;
  } = { candidate: null };

  const recordCandidate = (
    width: number,
    height: number,
    mimeType: AllowedImageMIME,
    res: TranscodeEncodeResult<TPayload>
  ) => {
    if (!bestState.candidate || res.sizeBytes < bestState.candidate.sizeBytes) {
      bestState.candidate = {
        width,
        height,
        mimeType,
        sizeBytes: res.sizeBytes,
        payload: res.payload,
      };
    }
  };

  const dim2048 = computeScaledDimensions(
    origWidth,
    origHeight,
    CLIENT_MAX_EDGE_PX
  );

  // Step 1: Preserve lossless PNG sharpness when original is PNG and scaled PNG <= 3.5 MiB
  if (origMime === "image/png") {
    const pngRes = await encode(dim2048.width, dim2048.height, "image/png");
    if (pngRes && pngRes.actualMime.toLowerCase() === "image/png") {
      recordCandidate(dim2048.width, dim2048.height, "image/png", pngRes);
      if (pngRes.sizeBytes <= passthroughMaxBytes) {
        return {
          ok: true,
          passthrough: false,
          width: dim2048.width,
          height: dim2048.height,
          mimeType: "image/png",
          sizeBytes: pngRes.sizeBytes,
          payload: pngRes.payload,
        };
      }
    }
  }

  let webpSupported = true;

  const tryEncode = async (
    dim: { width: number; height: number },
    targetMime: AllowedImageMIME,
    quality: number
  ): Promise<TranscodePipelineResult<TPayload> | null> => {
    if (targetMime === "image/webp" && !webpSupported) {
      return null;
    }
    const res = await encode(dim.width, dim.height, targetMime, quality);
    if (!res) {
      if (targetMime === "image/webp") webpSupported = false;
      return null;
    }
    const actualMime = res.actualMime.trim().toLowerCase();
    // Critical guard: if canvas.toBlob('image/webp') silently falls back to image/png, discard it.
    if (targetMime === "image/webp" && actualMime !== "image/webp") {
      webpSupported = false;
      return null;
    }
    if (targetMime === "image/jpeg" && actualMime !== "image/jpeg") {
      return null;
    }
    recordCandidate(dim.width, dim.height, targetMime, res);
    if (res.sizeBytes <= passthroughMaxBytes) {
      return {
        ok: true,
        passthrough: false,
        width: dim.width,
        height: dim.height,
        mimeType: targetMime,
        sizeBytes: res.sizeBytes,
        payload: res.payload,
      };
    }
    return null;
  };

  // Step 2: Deterministic quality + edge reduction ladder
  const dim1600 = computeScaledDimensions(origWidth, origHeight, 1600);
  const dim1280 = computeScaledDimensions(origWidth, origHeight, 1280);

  const attempts: Array<{
    dim: { width: number; height: number };
    mime: AllowedImageMIME;
    quality: number;
  }> = [
    { dim: dim2048, mime: "image/webp", quality: 0.9 },
    { dim: dim2048, mime: "image/jpeg", quality: 0.9 },
    { dim: dim2048, mime: "image/webp", quality: 0.85 },
    { dim: dim2048, mime: "image/jpeg", quality: 0.85 },
    { dim: dim2048, mime: "image/webp", quality: 0.8 },
    { dim: dim2048, mime: "image/jpeg", quality: 0.8 },
    { dim: dim1600, mime: "image/webp", quality: 0.85 },
    { dim: dim1600, mime: "image/jpeg", quality: 0.85 },
    { dim: dim1600, mime: "image/webp", quality: 0.8 },
    { dim: dim1600, mime: "image/jpeg", quality: 0.8 },
    { dim: dim1280, mime: "image/webp", quality: 0.8 },
    { dim: dim1280, mime: "image/jpeg", quality: 0.8 },
  ];

  for (const step of attempts) {
    const hit = await tryEncode(step.dim, step.mime, step.quality);
    if (hit) return hit;
  }

  // Accept best candidate if it fits within the 5 MiB server hard limit
  const bestCandidate = bestState.candidate;
  if (bestCandidate && bestCandidate.sizeBytes <= hardMaxBytes) {
    return {
      ok: true,
      passthrough: false,
      width: bestCandidate.width,
      height: bestCandidate.height,
      mimeType: bestCandidate.mimeType,
      sizeBytes: bestCandidate.sizeBytes,
      payload: bestCandidate.payload,
    };
  }

  return {
    ok: false,
    error: "图片经缩放压缩后仍超过 5 MiB 上限，请裁剪或降低分辨率后重试",
  };
}

function replaceExtensionForMime(
  filename: string,
  mime: AllowedImageMIME
): string {
  const ext =
    mime === "image/png" ? ".png" : mime === "image/webp" ? ".webp" : ".jpg";
  const base = (filename || "screenshot").trim() || "screenshot";
  const stripped = base.replace(/\.[a-zA-Z0-9]{1,8}$/, "");
  return `${stripped || "screenshot"}${ext}`;
}

async function decodeImageSource(file: File): Promise<{
  width: number;
  height: number;
  drawTo: (ctx: CanvasRenderingContext2D, w: number, h: number) => void;
  cleanup: () => void;
}> {
  if (typeof createImageBitmap === "function") {
    try {
      const bitmap = await createImageBitmap(file);
      return {
        width: bitmap.width,
        height: bitmap.height,
        drawTo: (ctx, w, h) => {
          ctx.drawImage(bitmap, 0, 0, w, h);
        },
        cleanup: () => {
          bitmap.close();
        },
      };
    } catch {
      // Fall back to HTMLImageElement decoding below
    }
  }

  const objectUrl = URL.createObjectURL(file);
  try {
    const img = await new Promise<HTMLImageElement>((resolve, reject) => {
      const el = new Image();
      el.onload = () => resolve(el);
      el.onerror = () =>
        reject(new Error("无法解析图片内容，请确认文件未损坏"));
      el.src = objectUrl;
    });
    return {
      width: img.naturalWidth || img.width,
      height: img.naturalHeight || img.height,
      drawTo: (ctx, w, h) => {
        ctx.drawImage(img, 0, 0, w, h);
      },
      cleanup: () => {
        URL.revokeObjectURL(objectUrl);
      },
    };
  } catch (err) {
    URL.revokeObjectURL(objectUrl);
    throw err;
  }
}

function canvasToBlob(
  canvas: HTMLCanvasElement,
  mime: string,
  quality?: number
): Promise<Blob | null> {
  return new Promise((resolve) => {
    try {
      canvas.toBlob((blob) => resolve(blob), mime, quality);
    } catch {
      resolve(null);
    }
  });
}

export interface PreparedImageResult {
  file: File;
  mimeType: AllowedImageMIME;
  width: number;
  height: number;
  sizeBytes: number;
  wasProcessed: boolean;
}

/**
 * Browser-side image preflight & threshold Canvas processing entry point.
 * Releases ImageBitmap / ObjectURL / Canvas backing buffers immediately after use.
 */
export async function prepareImageForUpload(
  file: File
): Promise<PreparedImageResult> {
  const typeCheck = validateImageFileType(file.type, file.name);
  if (!typeCheck.ok) {
    throw new Error(typeCheck.error);
  }

  const decoded = await decodeImageSource(file);
  const canvas =
    typeof document !== "undefined" ? document.createElement("canvas") : null;

  try {
    const { width, height } = decoded;
    if (width <= 0 || height <= 0) {
      throw new Error("图片尺寸无效，请重新选择有效的截图文件");
    }

    const pipelineRes = await runImageCompressionPipeline<Blob>({
      origMime: typeCheck.mimeType,
      origWidth: width,
      origHeight: height,
      origSizeBytes: file.size,
      encode: async (targetW, targetH, targetMime, quality) => {
        if (!canvas) return null;
        canvas.width = targetW;
        canvas.height = targetH;
        const ctx = canvas.getContext("2d");
        if (!ctx) return null;

        ctx.clearRect(0, 0, targetW, targetH);
        // Fill opaque background when converting to JPEG so transparent PNGs don't turn black
        if (targetMime === "image/jpeg") {
          ctx.fillStyle = "#ffffff";
          ctx.fillRect(0, 0, targetW, targetH);
        }
        ctx.imageSmoothingEnabled = true;
        ctx.imageSmoothingQuality = "high";
        decoded.drawTo(ctx, targetW, targetH);

        const blob = await canvasToBlob(canvas, targetMime, quality);
        if (!blob) return null;
        return {
          sizeBytes: blob.size,
          actualMime: blob.type || "",
          payload: blob,
        };
      },
    });

    if (!pipelineRes.ok) {
      throw new Error(pipelineRes.error);
    }

    if (pipelineRes.passthrough) {
      return {
        file,
        mimeType: pipelineRes.mimeType,
        width: pipelineRes.width,
        height: pipelineRes.height,
        sizeBytes: file.size,
        wasProcessed: false,
      };
    }

    const nextFilename = replaceExtensionForMime(
      file.name || "screenshot",
      pipelineRes.mimeType
    );
    const processedFile = new File([pipelineRes.payload], nextFilename, {
      type: pipelineRes.mimeType,
      lastModified: Date.now(),
    });

    return {
      file: processedFile,
      mimeType: pipelineRes.mimeType,
      width: pipelineRes.width,
      height: pipelineRes.height,
      sizeBytes: processedFile.size,
      wasProcessed: true,
    };
  } finally {
    decoded.cleanup();
    if (canvas) {
      canvas.width = 0;
      canvas.height = 0;
    }
  }
}

/**
 * Extracts image files from a clipboard paste event without disturbing plain text.
 */
export function extractImageFilesFromClipboard(
  clipboardData: DataTransfer | null | undefined
): File[] {
  if (!clipboardData) return [];
  const files: File[] = [];
  if (clipboardData.items && clipboardData.items.length > 0) {
    for (let i = 0; i < clipboardData.items.length; i += 1) {
      const item = clipboardData.items[i];
      if (item.kind === "file" && item.type.startsWith("image/")) {
        const file = item.getAsFile();
        if (file) {
          const fallbackName =
            file.name && file.name !== "image.png"
              ? file.name
              : `screenshot-${Date.now()}-${i + 1}.${file.type.split("/")[1]?.replace("jpeg", "jpg") || "png"}`;
          files.push(
            file.name
              ? file
              : new File([file], fallbackName, { type: file.type })
          );
        }
      }
    }
  }
  if (files.length === 0 && clipboardData.files && clipboardData.files.length > 0) {
    for (let i = 0; i < clipboardData.files.length; i += 1) {
      const file = clipboardData.files[i];
      if (
        file.type.startsWith("image/") ||
        inferMimeFromFilename(file.name).startsWith("image/")
      ) {
        files.push(file);
      }
    }
  }
  return files;
}

/**
 * Extracts files from a drag-and-drop DataTransfer payload.
 */
export function extractFilesFromDataTransfer(
  dataTransfer: DataTransfer | null | undefined
): File[] {
  if (!dataTransfer || !dataTransfer.files) return [];
  return Array.from(dataTransfer.files);
}
