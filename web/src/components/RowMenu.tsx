import { useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { MoreHorizontal, type LucideIcon } from "lucide-react";

export interface RowMenuItem {
  label: string;
  icon: LucideIcon;
  onClick: () => void;
  tone?: "danger" | undefined;
  disabled?: boolean | undefined;
  disabledReason?: string | undefined;
}

/** Estimated menu geometry, for flipping above the trigger when there isn't
 *  room below. w-56 below matches MENU_WIDTH_PX. */
const MENU_WIDTH_PX = 224;
const MENU_ITEM_HEIGHT_PX = 36;

/**
 * The row action menu. Rendered through a portal into document.body rather
 * than positioned relative to its trigger in place: the table's own
 * scroll-thin max-h-[34rem] overflow-auto container clips anything
 * absolutely positioned inside it. Positioning is computed in viewport
 * (fixed) coordinates from the trigger's own bounding rect instead.
 */
export function RowMenu({ items }: { items: RowMenuItem[] }) {
  const [open, setOpen] = useState(false);
  const [coords, setCoords] = useState<{ top: number; left: number } | null>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);

  function openMenu() {
    const rect = buttonRef.current?.getBoundingClientRect();
    if (!rect) return;
    const menuHeight = items.length * MENU_ITEM_HEIGHT_PX + 8;
    const opensUp = rect.bottom + menuHeight > window.innerHeight;
    setCoords({
      top: opensUp ? rect.top - menuHeight - 4 : rect.bottom + 4,
      left: Math.max(8, rect.right - MENU_WIDTH_PX),
    });
    setOpen(true);
  }

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: MouseEvent) => {
      const target = e.target as Node;
      if (buttonRef.current?.contains(target) || menuRef.current?.contains(target)) return;
      setOpen(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    const onScrollOrResize = () => { setOpen(false); };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    window.addEventListener("scroll", onScrollOrResize, true);
    window.addEventListener("resize", onScrollOrResize);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("scroll", onScrollOrResize, true);
      window.removeEventListener("resize", onScrollOrResize);
    };
  }, [open]);

  return (
    <>
      <button
        ref={buttonRef}
        type="button"
        onClick={() => { if (open) setOpen(false); else openMenu(); }}
        aria-label="Actions"
        aria-haspopup="menu"
        aria-expanded={open}
        className="rounded-lg p-1.5 text-text-muted hover:bg-surface-hover hover:text-text"
      >
        <MoreHorizontal size={16} />
      </button>
      {open && coords
        ? createPortal(
            <div
              ref={menuRef}
              role="menu"
              style={{ position: "fixed", top: coords.top, left: coords.left, width: MENU_WIDTH_PX }}
              className="z-50 rounded-lg border border-border bg-surface py-1 shadow-lg"
            >
              {items.map((it) => (
                <button
                  key={it.label}
                  type="button"
                  role="menuitem"
                  disabled={it.disabled}
                  title={it.disabledReason}
                  onClick={() => { setOpen(false); it.onClick(); }}
                  className={`flex w-full items-center gap-2 px-3 py-2 text-left text-sm disabled:cursor-not-allowed disabled:opacity-40 ${
                    it.tone === "danger" ? "text-danger hover:bg-danger/10" : "text-text hover:bg-surface-hover"
                  }`}
                >
                  <it.icon size={14} />
                  {it.label}
                </button>
              ))}
            </div>,
            document.body,
          )
        : null}
    </>
  );
}
