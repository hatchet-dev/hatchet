import { useTheme } from '@/components/hooks/use-theme.tsx';
import { useTenantDetails } from '@/hooks/use-tenant';
import type { User } from '@/lib/api';
import useApiMeta from '@/pages/auth/hooks/use-api-meta';
import type { PropsWithChildren } from 'react';
import React, { useCallback, useEffect, useMemo } from 'react';

declare global {
  interface Window {
    Pylon?: (command: string, ...args: unknown[]) => void;
    pylon?: {
      chat_settings: {
        app_id: string;
        email: string;
        name?: string;
        email_hash?: string;
      };
    };
  }
}

interface SupportChatProps {
  user?: User;
}

export const usePylon = () => {
  const { meta } = useApiMeta();

  const show = useCallback(() => {
    window.Pylon?.('show');
  }, []);

  return {
    enabled: Boolean(meta?.pylonAppId),
    show,
  };
};

const SupportChat: React.FC<PropsWithChildren & SupportChatProps> = ({
  user,
  children,
}) => {
  const { meta } = useApiMeta();
  const { currentlyVisibleTheme } = useTheme();

  const { tenant } = useTenantDetails();

  const APP_ID = useMemo(() => {
    if (!meta?.pylonAppId) {
      return null;
    }

    return meta?.pylonAppId;
  }, [meta?.pylonAppId]);

  useEffect(() => {
    if (!APP_ID) {
      return;
    }

    const pylonScript = `(function(){var e=window;var t=document;var n=function(){n.e(arguments)};n.q=[];n.e=function(e){n.q.push(e)};e.Pylon=n;var r=function(){var e=t.createElement("script");e.setAttribute("type","text/javascript");e.setAttribute("async","true");e.setAttribute("src","https://widget.usepylon.com/widget/${APP_ID}");var n=t.getElementsByTagName("script")[0];n.parentNode.insertBefore(e,n)};if(t.readyState==="complete"){r()}else if(e.addEventListener){e.addEventListener("load",r,false)}})();`;
    const script = document.createElement('script');
    script.innerHTML = pylonScript;
    document.body.append(script);
  }, [APP_ID]);

  useEffect(() => {
    if (!APP_ID) {
      return;
    }

    window.Pylon?.('setTheme', currentlyVisibleTheme);
  }, [APP_ID, currentlyVisibleTheme]);

  useEffect(() => {
    if (!APP_ID || !user) {
      return;
    }

    window.pylon = {
      chat_settings: {
        app_id: APP_ID,
        email: user.email,
        name: user.name,
        email_hash: user.emailHash,
      },
    };
    window.Pylon?.('hideChatBubble');

    window.Pylon?.('setNewIssueCustomFields', {
      user_id: user.metadata.id,
      tenant_name: tenant?.name,
      tenant_slug: tenant?.slug,
      tenant_id: tenant?.metadata?.id,
    });
  }, [user, APP_ID, tenant]);

  return children;
};

export default SupportChat;
