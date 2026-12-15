import { BananaMode } from '@/banana-mode/banana-mode';
import { SidebarProvider } from '@/components/hooks/use-sidebar';
import { ThemeProvider } from '@/components/hooks/use-theme';
import { DomainRedirectModal } from '@/components/modals/domain-redirect-modal';
import { Toaster } from '@/components/v1/ui/toaster';
import { RefetchIntervalProvider } from '@/contexts/refetch-interval-context';
import { SidePanelProvider } from '@/hooks/use-side-panel';
import { AppContextProvider } from '@/providers/app-context';
import { PostHogProvider } from '@/providers/posthog';
import { UserUniverseProvider } from '@/providers/user-universe';
import { Outlet } from '@tanstack/react-router';
import type { PropsWithChildren } from 'react';

function Root({ children }: PropsWithChildren) {
  return (
    <ThemeProvider defaultTheme="dark" storageKey="vite-ui-theme">
      <UserUniverseProvider>
        <AppContextProvider>
          <PostHogProvider>
            <SidePanelProvider>
              <RefetchIntervalProvider>
                <SidebarProvider>
                  {/* Root should not own scrolling; route shells decide their scroll behavior. */}
                  <div className="h-full w-full overflow-hidden">
                    <BananaMode />
                    <Toaster />
                    <DomainRedirectModal />
                    {children ?? <Outlet />}
                  </div>
                </SidebarProvider>
              </RefetchIntervalProvider>
            </SidePanelProvider>
          </PostHogProvider>
        </AppContextProvider>
      </UserUniverseProvider>
    </ThemeProvider>
  );
}

export default Root;
