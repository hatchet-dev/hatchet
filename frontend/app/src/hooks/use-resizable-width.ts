import type React from 'react';
import { useRef, useState } from 'react';

type ResizableWidthOptions = {
  defaultWidth: number;
  minWidth: number;
  maxWidth: number;
  label: string;
  keyboardStep?: number;
};

export function useResizableWidth({
  defaultWidth,
  minWidth,
  maxWidth,
  label,
  keyboardStep = 16,
}: ResizableWidthOptions) {
  const [width, setWidth] = useState(defaultWidth);
  const [isResizing, setIsResizing] = useState(false);
  const startRef = useRef({ x: 0, width: defaultWidth });

  const clamp = (w: number) =>
    Math.min(maxWidth, Math.max(minWidth, Math.round(w)));

  const handleProps = {
    role: 'separator',
    'aria-orientation': 'vertical',
    'aria-label': label,
    'aria-valuenow': width,
    'aria-valuemin': minWidth,
    'aria-valuemax': maxWidth,
    tabIndex: 0,
    'data-resizing': isResizing,
    onPointerDown: (e: React.PointerEvent<HTMLElement>) => {
      e.preventDefault();
      e.currentTarget.setPointerCapture(e.pointerId);
      startRef.current = { x: e.clientX, width };
      setIsResizing(true);
    },
    onPointerMove: (e: React.PointerEvent<HTMLElement>) => {
      if (isResizing) {
        setWidth(
          clamp(startRef.current.width + e.clientX - startRef.current.x),
        );
      }
    },
    onPointerUp: () => setIsResizing(false),
    onPointerCancel: () => setIsResizing(false),
    onDoubleClick: () => setWidth(defaultWidth),
    onKeyDown: (e: React.KeyboardEvent<HTMLElement>) => {
      const next =
        e.key === 'ArrowLeft'
          ? width - keyboardStep
          : e.key === 'ArrowRight'
            ? width + keyboardStep
            : e.key === 'Home'
              ? defaultWidth
              : undefined;
      if (next !== undefined) {
        e.preventDefault();
        setWidth(clamp(next));
      }
    },
  } satisfies React.HTMLAttributes<HTMLElement> & {
    'data-resizing': boolean;
  };

  return { width, isResizing, handleProps };
}
