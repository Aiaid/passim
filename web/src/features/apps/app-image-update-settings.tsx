import { useId, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Download, RefreshCw } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from '@/components/ui/alert-dialog';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import { api, type AppImageUpdate, type AppImageUpdateStatus } from '@/lib/api-client';

const activeStatuses = new Set<AppImageUpdateStatus>([
  'queued', 'preparing', 'switching', 'verifying', 'rolling_back',
]);
const warningStatuses = new Set<AppImageUpdateStatus>([
  'check_failed', 'failed', 'restored', 'rollback_failed', 'manual_review',
]);

type Operation =
  | { type: 'check' }
  | { type: 'install'; image: string }
  | { type: 'recovery' }
  | { type: 'policy'; autoInstall: boolean; hour: number };

function needsRecovery(status: AppImageUpdateStatus) {
  return status === 'manual_review' || status === 'rollback_failed';
}

function formatUtcHour(hour: number) {
  return `${String(hour).padStart(2, '0')}:00`;
}

export function AppImageUpdateSettings({ appId }: { appId: string }) {
  const { t, i18n } = useTranslation();
  const queryClient = useQueryClient();
  const autoId = useId();
  const hourId = useId();
  const [selection, setSelection] = useState<{ version: string; image: string } | null>(null);
  const [autoDraft, setAutoDraft] = useState<boolean | null>(null);
  const [hourDraft, setHourDraft] = useState<string | null>(null);
  const queryKey = ['app-image-update', appId] as const;

  const statusQuery = useQuery({
    queryKey,
    queryFn: ({ signal }) => api.getAppImageUpdate(appId, signal),
    refetchInterval: ({ state }) => {
      if (!state.data) return false;
      return activeStatuses.has(state.data.status) ? 2_000 : 30_000;
    },
  });

  const operation = useMutation({
    mutationFn: async (command: Operation) => {
      switch (command.type) {
        case 'check':
          return api.checkAppImageUpdate(appId);
        case 'install':
          await api.installAppImageUpdate(appId, command.image);
          return null;
        case 'recovery':
          return api.verifyAppImageRecovery(appId);
        case 'policy':
          return api.setAppImageUpdatePolicy(appId, {
            auto_install: command.autoInstall,
            window_hour_utc: command.hour,
          });
      }
    },
    onSuccess: async (result, command) => {
      await queryClient.cancelQueries({ queryKey });
      if (result) {
        queryClient.setQueryData(queryKey, result);
        if (command.type === 'policy') {
          setAutoDraft(null);
          setHourDraft(null);
        }
      } else {
        queryClient.setQueryData<AppImageUpdate>(queryKey, (previous) =>
          previous?.status === 'available' ? { ...previous, status: 'queued', detail: undefined } : previous,
        );
        await queryClient.invalidateQueries({ queryKey });
      }
    },
    onError: (_error, command) => {
      if (command.type === 'policy') {
        setAutoDraft(null);
        setHourDraft(null);
      }
      return queryClient.invalidateQueries({ queryKey });
    },
  });

  const update = statusQuery.data;
  const targetImage = update?.target_image;
  const active = !!update && activeStatuses.has(update.status);
  const recoveryRequired = !!update && needsRecovery(update.status);
  const unavailable = statusQuery.isError || operation.isPending;
  const canCheck = !!update && !unavailable && !active && !recoveryRequired;
  const canInstall = canCheck && update.status === 'available' && !!targetImage;
  const savedAutoInstall = update?.auto_install ?? true;
  const autoInstall = autoDraft ?? savedAutoInstall;
  const windowHour = update?.window_hour_utc ?? 3;
  const hour = hourDraft ?? String(windowHour);
  const validHour = /^\d{1,2}$/.test(hour) && Number(hour) < 24;
  const policyDirty = !!update && (autoInstall !== savedAutoInstall
    || (autoInstall && Number(hour) !== windowHour));
  const selectionValid = canInstall && selection?.image === targetImage;
  const statusLabel = (status: AppImageUpdateStatus) => t(`app.image_update.states.${status}`);
  const formatDate = (date: string) => new Date(date).toLocaleString(i18n.language);

  return (
    <AlertDialog open={!!selection} onOpenChange={(open) => {
      setSelection(open && canInstall && targetImage
        ? { version: update.target_version ?? '', image: targetImage }
        : null);
    }}>
      <Card>
        <CardHeader>
          <CardTitle className="text-base">{t('app.image_update.title')}</CardTitle>
        </CardHeader>
        <CardContent className="space-y-5 text-sm">
          {statusQuery.isPending && <p role="status">{t('common.loading')}</p>}
          {statusQuery.isError && (
            <div className="flex flex-wrap items-center gap-3">
              <p role="alert" className="text-destructive">{t('app.image_update.status_unavailable')}</p>
              <Button variant="outline" size="sm" disabled={statusQuery.isFetching} onClick={() => void statusQuery.refetch()}>
                {t('common.retry')}
              </Button>
            </div>
          )}
          {update && (
            <>
              <dl className="grid min-w-0 gap-x-5 gap-y-3 sm:grid-cols-2">
                <div className="space-y-1">
                  <dt className="text-muted-foreground">{t('app.image_update.running')}</dt>
                  <dd>{update.running_version || t('app.image_update.unknown')}</dd>
                  {update.running_image && <dd className="break-all font-mono text-xs">{update.running_image}</dd>}
                  {update.running_image_id && <dd className="break-all font-mono text-xs text-muted-foreground">{update.running_image_id}</dd>}
                </div>
                <div className="space-y-1">
                  <dt className="text-muted-foreground">{t('app.image_update.target')}</dt>
                  <dd>{update.target_version || t('app.image_update.no_target')}</dd>
                  {update.target_image && <dd className="break-all font-mono text-xs">{update.target_image}</dd>}
                </div>
                <div className="space-y-1">
                  <dt className="text-muted-foreground">{t('app.image_update.last_checked')}</dt>
                  <dd>{update.last_checked
                    ? <time dateTime={update.last_checked}>{formatDate(update.last_checked)}</time>
                    : t('app.image_update.never')}</dd>
                </div>
                <div className="space-y-1">
                  <dt className="text-muted-foreground">{t('app.image_update.latest_status')}</dt>
                  <dd role="status" aria-atomic="true" className="space-y-1">
                    <Badge variant={warningStatuses.has(update.status) ? 'outline' : 'secondary'}>
                      {active && <RefreshCw className="motion-safe:animate-spin" aria-hidden />}
                      {statusLabel(update.status)}
                    </Badge>
                    {update.detail && <p className="break-words">{update.detail}</p>}
                  </dd>
                </div>
              </dl>
              <div className="flex flex-wrap gap-2">
                <Button variant="outline" size="sm" disabled={!canCheck} onClick={() => operation.mutate({ type: 'check' })}>
                  <RefreshCw className="size-4" aria-hidden />
                  {t('app.image_update.check')}
                </Button>
                {update.status === 'available' && targetImage && (
                  <AlertDialogTrigger asChild>
                    <Button size="sm" disabled={!canInstall}>
                      <Download className="size-4" aria-hidden />
                      {t('app.image_update.install')}
                    </Button>
                  </AlertDialogTrigger>
                )}
              </div>
              {operation.isError && (
                <p role="alert" className="break-words text-destructive">
                  {t(`app.image_update.errors.${operation.variables?.type ?? 'check'}`)} {operation.error.message}
                </p>
              )}
              {recoveryRequired && (
                <div className="space-y-2 rounded-md border p-3">
                  <p>{t('app.image_update.recovery_help')}</p>
                  <Button variant="outline" size="sm" disabled={unavailable} onClick={() => operation.mutate({ type: 'recovery' })}>
                    {t('app.image_update.verify_recovery')}
                  </Button>
                </div>
              )}
              <div className="space-y-3 border-t pt-4">
                <div className="flex items-start justify-between gap-3">
                  <div className="space-y-1">
                    <Label htmlFor={autoId}>{t('app.image_update.auto')}</Label>
                    <p className="text-muted-foreground">{t('app.image_update.auto_help')}</p>
                  </div>
                  <Switch id={autoId} checked={autoInstall} disabled={unavailable} onCheckedChange={setAutoDraft} />
                </div>
                <p className="flex flex-wrap items-center gap-2" aria-live="polite">
                  <span>{savedAutoInstall ? t('app.image_update.auto_on', {
                    start: formatUtcHour(windowHour),
                    end: formatUtcHour((windowHour + 1) % 24),
                  }) : t('app.image_update.auto_off')}</span>
                  {update.policy_explicit !== undefined && (
                    <Badge variant="outline">
                      {t(update.policy_explicit ? 'app.image_update.policy_saved' : 'app.image_update.policy_default')}
                    </Badge>
                  )}
                </p>
                {autoInstall && (
                  <div className="flex flex-wrap items-center gap-2">
                    <Label htmlFor={hourId}>{t('app.image_update.window')}</Label>
                    <Input id={hourId} type="number" min={0} max={23} step={1} className="w-20" value={hour}
                      aria-invalid={!validHour} disabled={unavailable} onChange={(event) => setHourDraft(event.target.value)} />
                  </div>
                )}
                <Button variant="outline" size="sm" disabled={unavailable || !policyDirty || (autoInstall && !validHour)} onClick={() =>
                  operation.mutate({ type: 'policy', autoInstall, hour: autoInstall ? Number(hour) : windowHour })
                }>
                  {t('app.image_update.save_policy')}
                </Button>
              </div>
              <div className="space-y-2 border-t pt-4">
                <h3 className="font-medium">{t('app.image_update.history')}</h3>
                {update.history?.length ? (
                  <ul className="divide-y rounded-md border px-3">
                    {update.history.map((item) => (
                      <li key={item.id} className="space-y-1 py-2">
                        <div className="flex flex-wrap items-baseline justify-between gap-x-3">
                          <span className="font-medium">{statusLabel(item.status)} {item.version}</span>
                          <time dateTime={item.created_at} className="text-xs text-muted-foreground">{formatDate(item.created_at)}</time>
                        </div>
                        {item.image && <p className="break-all font-mono text-xs text-muted-foreground">{item.image}</p>}
                        {item.detail && <p className="break-words">{item.detail}</p>}
                        {needsRecovery(item.status) && (
                          <dl className="space-y-1 break-all text-xs">
                            {item.old_container && <div><dt>{t('app.image_update.old_container')}</dt><dd className="font-mono">{item.old_container}</dd></div>}
                            {item.old_image && <div><dt>{t('app.image_update.old_image')}</dt><dd className="font-mono">{item.old_image}</dd></div>}
                            {item.candidate && <div><dt>{t('app.image_update.candidate')}</dt><dd className="font-mono">{item.candidate}</dd></div>}
                          </dl>
                        )}
                      </li>
                    ))}
                  </ul>
                ) : <p className="text-muted-foreground">{t('app.image_update.no_history')}</p>}
              </div>
            </>
          )}
        </CardContent>
      </Card>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{t('app.image_update.confirm_title', { version: selection?.version })}</AlertDialogTitle>
          <AlertDialogDescription>
            {t(selectionValid ? 'app.image_update.confirm_help' : 'app.image_update.target_changed')}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <p className="break-all font-mono text-xs">{selection?.image}</p>
        <AlertDialogFooter>
          <AlertDialogCancel>{t('common.cancel')}</AlertDialogCancel>
          <AlertDialogAction disabled={!selectionValid} onClick={() => {
            if (selection && selectionValid) operation.mutate({ type: 'install', image: selection.image });
          }}>
            {t('app.image_update.install')}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
