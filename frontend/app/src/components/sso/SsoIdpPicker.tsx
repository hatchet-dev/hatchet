import { Button } from '@/components/v1/ui/button';
import { useSsoIdpPicker } from '@/hooks/sso/SsoSetupHooks';
import { PROVIDER_CONFIG } from '@/lib/sso/sso-constants';
import { PROVIDER_KEYS } from '@/lib/sso/sso-types';

export function SsoIdpPicker() {
  const { onProviderSelect } = useSsoIdpPicker();
  return (
    <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
      {PROVIDER_KEYS.map((p) => (
        <Button
          key={p}
          type="button"
          onClick={() => onProviderSelect(p)}
          className="cursor-pointer"
        >
          <span className="font-medium">{PROVIDER_CONFIG[p].displayName}</span>
        </Button>
      ))}
    </div>
  );
}
