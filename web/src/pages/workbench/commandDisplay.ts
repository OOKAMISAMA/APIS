import type { ApprovalDecisionRequest } from "@/lib/api";

export const COMMAND_COLLAPSED_MAX_HEIGHT_PX = 272; // 17rem (~13 lines at 12px leading-relaxed)
export const DEFAULT_EDIT_MIN_ROWS = 4;
export const DEFAULT_EDIT_MAX_ROWS = 16;
export const DEFAULT_CHARS_PER_LINE = 56;

export interface CommandTextMetrics {
  lineCount: number;
  isMultiline: boolean;
  estimatedWrappedLines: number;
}

/**
 * Inspects a raw shell command string without mutating its content.
 */
export function analyzeCommandText(
  command: string,
  charsPerLine: number = DEFAULT_CHARS_PER_LINE
): CommandTextMetrics {
  if (!command) {
    return {
      lineCount: 0,
      isMultiline: false,
      estimatedWrappedLines: 0,
    };
  }

  const safeCharsPerLine = Math.max(16, Math.floor(charsPerLine));
  const normalized = command.replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");
  if (lines.length > 1 && lines[lines.length - 1] === "") {
    lines.pop();
  }

  const lineCount = lines.length;
  const isMultiline = lineCount > 1 || normalized.includes("\n");
  const estimatedWrappedLines = lines.reduce((sum, line) => {
    const visualLines = Math.max(1, Math.ceil(line.length / safeCharsPerLine));
    return sum + visualLines;
  }, 0);

  return {
    lineCount,
    isMultiline,
    estimatedWrappedLines,
  };
}

/**
 * Computes a comfortable initial textarea row count for inline editing so
 * multi-line scripts and wrapped long commands have ample vertical visibility.
 */
export function computeCommandTextareaRows(
  command: string,
  options?: {
    minRows?: number;
    maxRows?: number;
    charsPerLine?: number;
  }
): number {
  const minRows = options?.minRows ?? DEFAULT_EDIT_MIN_ROWS;
  const maxRows = options?.maxRows ?? DEFAULT_EDIT_MAX_ROWS;
  const charsPerLine = options?.charsPerLine ?? DEFAULT_CHARS_PER_LINE;

  const { estimatedWrappedLines } = analyzeCommandText(command, charsPerLine);
  const desired = estimatedWrappedLines > 0 ? estimatedWrappedLines + 1 : minRows;
  return Math.min(maxRows, Math.max(minRows, desired));
}

export interface ApprovalSubmissionResolution {
  canSubmit: boolean;
  isModified: boolean;
  isEmptyDraft: boolean;
  payload: ApprovalDecisionRequest | null;
}

/**
 * Resolves approval / modified-command submission payload while strictly
 * preserving raw command text (never stripping internal indentation, newlines,
 * or introducing soft-wrap artifacts).
 */
export function resolveApprovalSubmission(input: {
  originalCommand: string;
  draftCommand: string;
  isEditing: boolean;
  isL3: boolean;
  l3Confirmed: boolean;
}): ApprovalSubmissionResolution {
  const { originalCommand, draftCommand, isEditing, isL3, l3Confirmed } = input;
  const isEmptyDraft = isEditing && draftCommand.trim() === "";
  const isModified =
    isEditing && !isEmptyDraft && draftCommand !== originalCommand;

  if (isEmptyDraft || (isL3 && !l3Confirmed)) {
    return {
      canSubmit: false,
      isModified,
      isEmptyDraft,
      payload: null,
    };
  }

  if (isModified) {
    return {
      canSubmit: true,
      isModified: true,
      isEmptyDraft: false,
      payload: {
        action: "modify",
        modified_command: draftCommand,
        confirm_high_risk: isL3 ? true : undefined,
      },
    };
  }

  return {
    canSubmit: true,
    isModified: false,
    isEmptyDraft: false,
    payload: {
      action: "approve",
      confirm_high_risk: isL3 ? true : undefined,
    },
  };
}

/**
 * Copies the raw command string verbatim to the clipboard without adding
 * shell prompt prefixes or artificial line breaks.
 */
export async function copyCommandText(command: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(command);
      return true;
    } catch {
      // Fall back to execCommand below.
    }
  }

  if (typeof document === "undefined") {
    return false;
  }

  try {
    const textarea = document.createElement("textarea");
    textarea.value = command;
    textarea.setAttribute("readonly", "");
    textarea.style.position = "fixed";
    textarea.style.opacity = "0";
    textarea.style.pointerEvents = "none";
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}
