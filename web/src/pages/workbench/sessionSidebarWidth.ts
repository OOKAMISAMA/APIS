export const SESSION_LIST_WIDTH_STORAGE_KEY =
  "apis_workbench_session_list_width";

export const SESSION_LIST_MIN_WIDTH = 200;
export const SESSION_LIST_MAX_WIDTH = 460;
export const SESSION_LIST_DEFAULT_WIDTH = 240;
export const SESSION_LIST_MAX_CONTAINER_RATIO = 0.4;
export const SESSION_LIST_KEYBOARD_STEP = 16;

type StorageReader = Pick<Storage, "getItem">;
type StorageWriter = Pick<Storage, "setItem">;

function getDefaultBrowserStorage(): Storage | null {
  if (typeof window === "undefined") {
    return null;
  }
  try {
    return window.localStorage ?? null;
  } catch {
    return null;
  }
}

/**
 * Computes the effective upper width limit for the desktop session sidebar.
 * Respects both the absolute 460px ceiling and 40% of the workbench container
 * width while guaranteeing a floor of 200px so narrow viewports never invert bounds.
 */
export function getSessionListMaxWidth(containerWidth?: number | null): number {
  if (
    typeof containerWidth === "number" &&
    Number.isFinite(containerWidth) &&
    containerWidth > 0
  ) {
    const ratioCap = Math.floor(
      containerWidth * SESSION_LIST_MAX_CONTAINER_RATIO
    );
    return Math.max(
      SESSION_LIST_MIN_WIDTH,
      Math.min(SESSION_LIST_MAX_WIDTH, ratioCap)
    );
  }
  return SESSION_LIST_MAX_WIDTH;
}

/**
 * Clamps a candidate sidebar width into [200, getSessionListMaxWidth(containerWidth)].
 */
export function clampSessionListWidth(
  width: number,
  containerWidth?: number | null
): number {
  const numericWidth =
    typeof width === "number" && Number.isFinite(width)
      ? Math.round(width)
      : SESSION_LIST_DEFAULT_WIDTH;
  const maxWidth = getSessionListMaxWidth(containerWidth);
  return Math.min(maxWidth, Math.max(SESSION_LIST_MIN_WIDTH, numericWidth));
}

/**
 * Parses a raw persisted width string from localStorage.
 * Non-numeric, NaN, empty, or out-of-range (< 200 or > 460) values safely fall back
 * to SESSION_LIST_DEFAULT_WIDTH (then clamped to containerWidth if provided).
 */
export function parseStoredSessionListWidth(
  raw: string | null | undefined,
  containerWidth?: number | null
): number {
  if (typeof raw !== "string") {
    return clampSessionListWidth(SESSION_LIST_DEFAULT_WIDTH, containerWidth);
  }
  const trimmed = raw.trim();
  if (!trimmed) {
    return clampSessionListWidth(SESSION_LIST_DEFAULT_WIDTH, containerWidth);
  }
  const parsed = Number(trimmed);
  if (
    !Number.isFinite(parsed) ||
    parsed < SESSION_LIST_MIN_WIDTH ||
    parsed > SESSION_LIST_MAX_WIDTH
  ) {
    return clampSessionListWidth(SESSION_LIST_DEFAULT_WIDTH, containerWidth);
  }
  return clampSessionListWidth(parsed, containerWidth);
}

/**
 * Reads and validates the persisted session sidebar width from storage.
 * Gracefully handles private-browsing / SecurityError exceptions.
 */
export function readSessionListWidth(
  storage?: StorageReader | null,
  containerWidth?: number | null
): number {
  const target = storage === undefined ? getDefaultBrowserStorage() : storage;
  if (!target) {
    return clampSessionListWidth(SESSION_LIST_DEFAULT_WIDTH, containerWidth);
  }
  try {
    const raw = target.getItem(SESSION_LIST_WIDTH_STORAGE_KEY);
    return parseStoredSessionListWidth(raw, containerWidth);
  } catch {
    return clampSessionListWidth(SESSION_LIST_DEFAULT_WIDTH, containerWidth);
  }
}

/**
 * Persists a clamped session sidebar width to storage.
 * Returns true when written successfully, or false when storage is unavailable/throws.
 */
export function writeSessionListWidth(
  width: number,
  storage?: StorageWriter | null
): boolean {
  const target = storage === undefined ? getDefaultBrowserStorage() : storage;
  if (!target) {
    return false;
  }
  const clamped = clampSessionListWidth(width);
  try {
    target.setItem(SESSION_LIST_WIDTH_STORAGE_KEY, String(clamped));
    return true;
  } catch {
    return false;
  }
}

/**
 * Resets the session sidebar width back to SESSION_LIST_DEFAULT_WIDTH and syncs storage.
 */
export function resetSessionListWidth(
  storage?: StorageWriter | null,
  containerWidth?: number | null
): number {
  const nextWidth = clampSessionListWidth(
    SESSION_LIST_DEFAULT_WIDTH,
    containerWidth
  );
  writeSessionListWidth(nextWidth, storage);
  return nextWidth;
}
