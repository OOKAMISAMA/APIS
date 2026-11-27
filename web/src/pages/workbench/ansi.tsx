import React from "react";

interface AnsiStyleState {
  fg?: string;
  bg?: string;
  bold: boolean;
  dim: boolean;
  underline: boolean;
}

const ANSI_FG_COLORS: Record<number, string> = {
  30: "text-slate-500",
  31: "text-rose-400",
  32: "text-emerald-400",
  33: "text-amber-300",
  34: "text-blue-400",
  35: "text-purple-400",
  36: "text-cyan-400",
  37: "text-slate-100",
  90: "text-slate-400",
  91: "text-rose-300",
  92: "text-emerald-300",
  93: "text-amber-200",
  94: "text-blue-300",
  95: "text-purple-300",
  96: "text-cyan-300",
  97: "text-white",
};

const ANSI_BG_COLORS: Record<number, string> = {
  40: "bg-slate-900",
  41: "bg-rose-500/25",
  42: "bg-emerald-500/25",
  43: "bg-amber-500/25",
  44: "bg-blue-500/25",
  45: "bg-purple-500/25",
  46: "bg-cyan-500/25",
  47: "bg-slate-200/20",
  100: "bg-slate-700/40",
  101: "bg-rose-500/35",
  102: "bg-emerald-500/35",
  103: "bg-amber-500/35",
  104: "bg-blue-500/35",
  105: "bg-purple-500/35",
  106: "bg-cyan-500/35",
  107: "bg-slate-100/30",
};

// Matches CSI SGR codes (\x1b[...m) and strips other unsafe control escape sequences.
// eslint-disable-next-line no-control-regex
const ANSI_TOKEN_RE = /\x1b\[([0-9;]*)m|\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;

function applySgrCodes(state: AnsiStyleState, rawCodes: string): AnsiStyleState {
  const next: AnsiStyleState = { ...state };
  const codes = rawCodes
    .split(";")
    .map((part) => (part === "" ? 0 : Number(part)))
    .filter((n) => Number.isFinite(n));

  if (codes.length === 0) {
    return { bold: false, dim: false, underline: false };
  }

  for (const code of codes) {
    if (code === 0) {
      next.fg = undefined;
      next.bg = undefined;
      next.bold = false;
      next.dim = false;
      next.underline = false;
    } else if (code === 1) {
      next.bold = true;
    } else if (code === 2) {
      next.dim = true;
    } else if (code === 4) {
      next.underline = true;
    } else if (code === 22) {
      next.bold = false;
      next.dim = false;
    } else if (code === 24) {
      next.underline = false;
    } else if (code === 39) {
      next.fg = undefined;
    } else if (code === 49) {
      next.bg = undefined;
    } else if (ANSI_FG_COLORS[code]) {
      next.fg = ANSI_FG_COLORS[code];
    } else if (ANSI_BG_COLORS[code]) {
      next.bg = ANSI_BG_COLORS[code];
    }
  }
  return next;
}

function styleToClassName(state: AnsiStyleState): string | undefined {
  const parts: string[] = [];
  if (state.fg) parts.push(state.fg);
  if (state.bg) parts.push(state.bg);
  if (state.bold) parts.push("font-semibold");
  if (state.dim) parts.push("opacity-70");
  if (state.underline) parts.push("underline");
  return parts.length > 0 ? parts.join(" ") : undefined;
}

export interface AnsiSegment {
  text: string;
  className?: string;
}

export function parseAnsiText(input: string): AnsiSegment[] {
  if (!input) return [];

  const segments: AnsiSegment[] = [];
  let state: AnsiStyleState = { bold: false, dim: false, underline: false };
  let lastIndex = 0;

  ANSI_TOKEN_RE.lastIndex = 0;
  let match: RegExpExecArray | null;

  while ((match = ANSI_TOKEN_RE.exec(input)) !== null) {
    if (match.index > lastIndex) {
      segments.push({
        text: input.slice(lastIndex, match.index),
        className: styleToClassName(state),
      });
    }
    if (match[1] !== undefined) {
      state = applySgrCodes(state, match[1]);
    }
    lastIndex = ANSI_TOKEN_RE.lastIndex;
  }

  if (lastIndex < input.length) {
    segments.push({
      text: input.slice(lastIndex),
      className: styleToClassName(state),
    });
  }

  return segments;
}

/**
 * Safe React renderer for terminal output containing ANSI SGR color sequences.
 * Never uses dangerouslySetInnerHTML.
 */
export const AnsiOutput: React.FC<{
  text: string;
  className?: string;
}> = React.memo(({ text, className }) => {
  const segments = React.useMemo(() => parseAnsiText(text), [text]);

  return (
    <span className={className}>
      {segments.map((seg, idx) =>
        seg.className ? (
          <span key={idx} className={seg.className}>
            {seg.text}
          </span>
        ) : (
          <React.Fragment key={idx}>{seg.text}</React.Fragment>
        )
      )}
    </span>
  );
});
AnsiOutput.displayName = "AnsiOutput";

export function splitOutputLines(text: string): string[] {
  if (!text) return [];
  const normalized = text.replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");
  // Drop a single trailing empty line caused by final newline.
  if (lines.length > 1 && lines[lines.length - 1] === "") {
    lines.pop();
  }
  return lines;
}
