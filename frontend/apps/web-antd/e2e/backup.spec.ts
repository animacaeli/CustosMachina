import { ensureAdmin, login } from './auth';
import { expect, test } from './fixtures';

test('手动备份只提交一次，历史按受理编号跟踪到完成', async ({ page }) => {
  await ensureAdmin();
  await login(page);
  const success = (data: unknown) => ({ json: { code: 0, data } });
  const job = {
    id: 6,
    name: 'snapshot-demo',
    type: 'platform_self',
    storage: 'local',
    localDir: '/backups',
    enabled: true,
    retentionCount: 2,
  };
  const run = {
    id: 9,
    jobId: job.id,
    status: 'running',
    trigger: 'manual',
    startedAt: '2026-12-14T00:00:00Z',
  };
  const requests: string[] = [];
  let reads = 0;
  await page.route('**/api/backup-jobs', (route) =>
    route.fulfill(success([job])),
  );
  await page.route(/\/api\/backup-jobs\/6\/run(\?.*)?$/, (route) => {
    requests.push(route.request().url());
    return route.fulfill(success(run));
  });
  await page.route('**/api/backup-jobs/6/runs', (route) => {
    reads++;
    const current =
      reads === 1
        ? run
        : { ...run, status: 'success', artifact: 'drill.tar.gz' };
    return route.fulfill(
      success([
        { ...run, id: 10, status: 'failed', output: 'another run' },
        current,
      ]),
    );
  });
  await page.goto('/system/backup');
  const start = page.getByRole('button', { name: '立即备份' });
  await start.click();
  await expect(page.getByText('运行中', { exact: true })).toBeVisible();
  await expect(start).toBeDisabled();
  await expect(page.getByText('drill.tar.gz', { exact: true })).toBeVisible({
    timeout: 8000,
  });
  await expect(page.getByText(/备份 #9 已生成.*恢复需单独验证/)).toBeVisible();
  await expect(start).toBeEnabled();
  expect(requests).toHaveLength(1);
  expect(new URL(requests[0] ?? 'about:blank').searchParams.get('async')).toBe(
    'true',
  );
});
