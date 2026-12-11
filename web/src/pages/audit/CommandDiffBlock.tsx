import { useEffect, useMemo, useRef, useState } from "react";
import { AUDIT_DIFF_COLLAPSED_MAX_HEIGHT_PX } from "./auditUtils";
import {
  buildCommandDiffModel,
  renderCommandDiffBlockView,
} from "./commandDiffCore";

interface CommandDiffBlockProps {
  originalCommand: string;
  finalCommand: string;
  defaultWrap?: boolean;
}

export function CommandDiffBlock({
  originalCommand,
  finalCommand,
  defaultWrap = true,
}: CommandDiffBlockProps) {
  const [wrapLines, setWrapLines] = useState(defaultWrap);
  const [expanded, setExpanded] = useState(false);
  const [overflowsHeight, setOverflowsHeight] = useState(false);
  const viewportRef = useRef<HTMLDivElement | null>(null);

  const model = useMemo(
    () => buildCommandDiffModel(originalCommand, finalCommand),
    [originalCommand, finalCommand]
  );

  useEffect(() => {
    setExpanded(false);
  }, [originalCommand, finalCommand]);

  useEffect(() => {
    const el = viewportRef.current;
    if (!el) return undefined;

    const measure = () => {
      const exceedsCap = expanded
        ? el.scrollHeight > AUDIT_DIFF_COLLAPSED_MAX_HEIGHT_PX + 2
        : el.scrollHeight > el.clientHeight + 2;
      setOverflowsHeight(exceedsCap);
    };

    measure();
    const raf = requestAnimationFrame(measure);

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(measure);
      observer.observe(el);
    }

    return () => {
      cancelAnimationFrame(raf);
      observer?.disconnect();
    };
  }, [originalCommand, finalCommand, wrapLines, expanded]);

  return renderCommandDiffBlockView({
    model,
    wrapLines,
    expanded,
    overflowsHeight,
    viewportRef,
    onToggleWrap: () => {
      setWrapLines((prev) => !prev);
      setExpanded(false);
    },
    onToggleExpand: () => setExpanded((prev) => !prev),
  });
}
