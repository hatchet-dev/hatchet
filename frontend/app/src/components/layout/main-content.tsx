import { cn } from '@/lib/utils';
import type { ReactNode } from 'react';

export function MainContent({
  contentPadding = 'default',
  children,
}: {
  contentPadding?: 'default' | 'none';
  children: ReactNode;
}) {
  return (
    <div className="relative h-full overflow-hidden bg-background dark:bg-[#050A23] md:rounded-tl-xl">
      <div
        className={cn(
          'h-full overflow-y-auto',
          contentPadding === 'default' &&
            'p-4 [scrollbar-gutter:stable_both-edges]',
        )}
      >
        {children}
      </div>
      {/* Inset shadows paint under children, so the edge lines need their own layer to stay visible over unpadded content. */}
      <div
        aria-hidden
        className="pointer-events-none absolute inset-0 z-40 shadow-[inset_1px_0_0_0_hsl(var(--border)/0.5),inset_0_1px_0_0_hsl(var(--border)/0.5)] md:rounded-tl-xl"
      />
    </div>
  );
}
