import { useTranslation } from 'react-i18next';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Power, PowerOff } from 'lucide-react';
import { Button } from '@/components/ui/Button';
import ModalManager from '@/lib/modals';
import { APIClient } from '@/lib/api';
import { AccessKey } from '@/types';

// AccessKeyStatusBadge tells whether a key is active or inactive.
export function AccessKeyStatusBadge({ status }: { status: AccessKey['status'] }) {
  const { t } = useTranslation('users');
  return (
    <span className={`inline-flex items-center px-2 py-1 rounded-full text-xs font-medium border ${
      status === 'active'
        ? 'bg-green-100 dark:bg-green-900/30 text-green-800 dark:text-green-400 border-green-200 dark:border-green-800'
        : 'bg-gray-100 dark:bg-gray-900/30 text-gray-800 dark:text-gray-400 border-border'
    }`}>
      {t(status)}
    </span>
  );
}

// AccessKeyStatusButton deactivates a key, once confirmed, or activates it again.
export function AccessKeyStatusButton({ accessKey }: { accessKey: AccessKey }) {
  const { t } = useTranslation('users');
  const queryClient = useQueryClient();
  const deactivate = accessKey.status === 'active';
  const mutation = useMutation({
    mutationFn: () => APIClient.setAccessKeyStatus(accessKey.userId, accessKey.id, deactivate ? 'inactive' : 'active'),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['accessKeys'] });
      ModalManager.toast('success', t(deactivate ? 'accessKeyDeactivatedSuccess' : 'accessKeyActivatedSuccess'));
    },
    onError: (error: Error) => ModalManager.apiError(error),
  });

  const handleClick = async () => {
    if (deactivate) {
      const result = await ModalManager.fire({
        icon: 'warning',
        title: t('deactivateAccessKeyQuestion'),
        html: `<p>${t('deactivateAccessKeyMessage', { keyId: accessKey.id })}</p>`,
        showCancelButton: true,
        confirmButtonText: t('deactivate'),
        cancelButtonText: t('cancel'),
      });
      if (!result.isConfirmed) return;
    }
    mutation.mutate();
  };

  return (
    <Button
      variant="ghost"
      size="sm"
      onClick={handleClick}
      disabled={mutation.isPending}
      title={t(deactivate ? 'deactivateAccessKey' : 'activateAccessKey')}
    >
      {deactivate ? <PowerOff className="h-4 w-4" /> : <Power className="h-4 w-4" />}
    </Button>
  );
}
