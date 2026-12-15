import React from "react";
import { cn } from "@/lib/utils";
import {
  PortalPopover,
  type PortalAlign,
  type PortalSide,
} from "@/components/ui/portal-popover";

export type PortalMenuSide = PortalSide;
export type PortalMenuAlign = PortalAlign;

export interface PortalMenuProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  triggerRef: React.RefObject<HTMLElement | null>;
  align?: PortalMenuAlign;
  preferredSide?: PortalMenuSide;
  sideOffset?: number;
  viewportPadding?: number;
  zIndexClass?: string;
  id?: string;
  ariaLabel?: string;
  autoFocusSelector?: string;
  className?: string;
  testId?: string;
  children: React.ReactNode;
}

export const ENABLED_MENUITEM_SELECTOR =
  '[role="menuitem"]:not([disabled]):not([aria-disabled="true"]), [role="menuitemradio"]:not([disabled]):not([aria-disabled="true"]), [role="menuitemcheckbox"]:not([disabled]):not([aria-disabled="true"])';

/**
 * Portal-mounted ARIA menu anchored to a trigger element via `position: fixed`.
 * Wraps `PortalPopover` with menu semantics, auto-focus on first enabled item,
 * Arrow/Home/End roving focus, Tab/Escape/outside-click dismissal, and focus restoration.
 */
export const PortalMenu: React.FC<PortalMenuProps> = ({
  open,
  onOpenChange,
  triggerRef,
  align = "end",
  preferredSide = "bottom",
  sideOffset = 4,
  viewportPadding = 8,
  zIndexClass = "z-50",
  id,
  ariaLabel,
  autoFocusSelector = ENABLED_MENUITEM_SELECTOR,
  className,
  testId,
  children,
}) => {
  return (
    <PortalPopover
      open={open}
      onOpenChange={onOpenChange}
      triggerRef={triggerRef}
      align={align}
      preferredSide={preferredSide}
      sideOffset={sideOffset}
      viewportPadding={viewportPadding}
      zIndexClass={zIndexClass}
      id={id}
      role="menu"
      ariaLabel={ariaLabel}
      testId={testId}
      closeOnOutsideClick
      closeOnEscape
      closeOnTab
      restoreFocusOnEscape
      autoFocusSelector={autoFocusSelector}
      rovingFocusSelector={ENABLED_MENUITEM_SELECTOR}
      className={cn(
        "rounded-lg border border-border bg-popover p-1 text-left text-popover-foreground shadow-xl",
        className
      )}
    >
      {children}
    </PortalPopover>
  );
};
