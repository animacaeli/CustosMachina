import { ensureAdmin, login } from './auth';
import { expect, test } from './fixtures';
import { createProject } from './helpers';

test.beforeAll(async () => {
  await ensureAdmin();
});

test.beforeEach(async ({ page }) => {
  await login(page);
});

test('项目创建成功且表格行含名称/仓库路径（v0.12.2 回归）', async ({
  page,
}) => {
  const name = `e2e-proj-${Date.now()}`;
  await createProject(page, name);
  await expect(
    page.getByText(name).first(),
    '项目名应出现在表格中',
  ).toBeVisible({ timeout: 5000 });
  await expect(page.getByText('org/demo').first()).toBeVisible();
});

test('发布走确认抽屉：点击打开发布面板、取消不产生发布请求（独立复核 R2 加深）', async ({
  page,
}) => {
  const name = `e2e-rel-${Date.now()}`;
  await createProject(page, name);
  // 发布按钮（primary）正常点击 → 发布抽屉（确认层级：发布必须经抽屉
  // 确认，v0.12.1）。行内定位：表格每行都有「发 布」（antd 两字按钮带
  // 全角空格），全局 .first() 会在多项目行间歧义。不隐藏悬浮球、不
  // force——此前对按钮的真实遮挡者是创建项目后自动弹出的详情抽屉
  // （helper 已关闭）；E2E 不得修改被测 UI（v0.12.16 独立复核 R3）
  await page
    .locator('tr', { hasText: name })
    .getByRole('button', { name: '发 布' })
    .click();
  // 详情抽屉关闭后 DOM 残留（antd 不销毁），按 :visible 断言当前抽屉
  const drawer = page.locator('.ant-drawer-content:visible');
  await expect(drawer).toBeVisible({ timeout: 5000 });

  // 取消语义（独立复核 R2）：关闭抽屉不得发出任何发布 POST——
  // 「存在按钮」不是发布验收，副作用断言才是
  const releasePosts: string[] = [];
  page.on('request', (r) => {
    if (r.method() === 'POST' && r.url().includes('/api/releases')) {
      releasePosts.push(r.url());
    }
  });
  await page.locator('.ant-drawer-close:visible').first().click();
  await expect(page.locator('.ant-drawer-content:visible')).toHaveCount(0, {
    timeout: 5000,
  });
  await page.waitForTimeout(500); // 关闭动画期间潜在的迟发请求
  expect(releasePosts, '取消抽屉不应触发发布请求').toEqual([]);
});

test('切换项目后不沿用标签，同标签必须重选，确认展示目标且取消无副作用', async ({
  page,
}) => {
  const projects = [1, 2, 3].map((id) => ({
    id,
    name: `release-demo-${id}`,
    repoPath: `org/demo-${id}`,
  }));
  const success = (data: unknown) => ({ json: { code: 0, data } });
  const posts: string[] = [];
  await page.route('**/api/projects', (route) =>
    route.fulfill(success(projects)),
  );
  await page.route(/\/api\/projects\/[123]$/, (route) => {
    const id = Number(route.request().url().split('/').at(-1));
    return route.fulfill(
      success({
        project: projects[id - 1],
        targets: [
          {
            projectId: id,
            envType: 'prod',
            runtime: 'compose',
            serverId: id + 10,
          },
        ],
      }),
    );
  });
  await page.route('**/api/releases**', (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (req.method() === 'POST') {
      posts.push(req.url());
      return route.abort();
    }
    const id = url.searchParams.get('projectId');
    if (url.pathname.endsWith('/passed-tags')) {
      return route.fulfill(success(id === '2' ? [] : ['v1.1.0']));
    }
    return route.fulfill(
      success(
        url.pathname.endsWith('active-color')
          ? { color: 'blue', promoted: '' }
          : { items: [], total: 0 },
      ),
    );
  });
  await page.goto('/envs/prod');
  const open = (id: number) =>
    page
      .locator('tr', { hasText: `release-demo-${id}` })
      .getByRole('button', { name: '发 布' })
      .click();
  const drawer = page.locator('.ant-drawer-content:visible');
  const publish = drawer.getByRole('button', { name: '发 布' });
  const choose = async () => {
    await drawer.locator('.ant-select-selector').click();
    await page
      .locator('.ant-select-item-option-content:visible')
      .filter({ hasText: 'v1.1.0' })
      .first()
      .click();
  };
  await open(1);
  await expect(drawer.getByText(/Compose 主机 #11/)).toBeVisible();
  await choose();
  await expect(publish).toBeEnabled();
  await drawer.locator('.ant-drawer-close').click();
  await open(2);
  await expect(drawer.getByText(/暂无已通过 CI/)).toBeVisible();
  await expect(drawer.getByText('v1.1.0')).toHaveCount(0);
  await expect(publish).toBeDisabled();
  await drawer.locator('.ant-drawer-close').click();
  await open(3);
  await expect(drawer.getByText(/Compose 主机 #13/)).toBeVisible();
  await expect(publish).toBeDisabled();
  await choose();
  await publish.click();
  const dialog = page.locator('.ant-modal-content:visible');
  await expect(dialog).toContainText('release-demo-3');
  await expect(dialog).toContainText('Compose 主机 #13');
  await expect(dialog).toContainText('v1.1.0');
  await dialog.getByRole('button', { name: /取\s*消/ }).click();
  await expect(dialog).toHaveCount(0);
  expect(posts).toEqual([]);
});

test('Compose 灰度按受理编号轮询，健康检查失败不重复提交', async ({ page }) => {
  const project = { id: 71, name: 'canary-async', repoPath: 'org/canary' };
  const target = {
    envType: 'canary',
    projectId: project.id,
    runtime: 'compose',
    serverId: 8,
  };
  const tag = 'canary-v1';
  const success = (data: unknown) => ({ json: { code: 0, data } });
  const submissions: unknown[] = [];
  const receipt = {
    ...target,
    id: 93,
    output: '灰度发布已受理',
    status: 'running',
    tag,
  };
  let done = false;
  await page.route('**/api/projects', (route) =>
    route.fulfill(success([project])),
  );
  await page.route('**/api/projects/71', (route) =>
    route.fulfill(success({ project, targets: [target] })),
  );
  await page.route('**/api/releases**', (route) => {
    const req = route.request();
    const { pathname } = new URL(req.url());
    if (req.method() === 'POST') {
      submissions.push(req.postDataJSON());
      return route.fulfill(success(receipt));
    }
    if (pathname.endsWith('/passed-tags')) return route.fulfill(success([tag]));
    const result = {
      ...receipt,
      output: '灰度健康检查失败，已清理候选域',
      status: 'failed',
    };
    if (pathname.endsWith('/93')) {
      done = true;
      return route.fulfill(success(result));
    }
    const items = submissions.length > 0 ? [done ? result : receipt] : [];
    return route.fulfill(success({ items, total: items.length }));
  });

  await page.goto('/envs/canary');
  await page
    .locator('tr', { hasText: project.name })
    .getByRole('button', { name: '发 布' })
    .click();
  const drawer = page.locator('.ant-drawer-content:visible');
  await expect(drawer.getByText(/Compose 主机 #8/)).toBeVisible();
  await drawer.locator('.ant-select-selector').click();
  await page
    .locator('.ant-select-item-option-content:visible')
    .filter({ hasText: tag })
    .first()
    .click();
  await drawer.getByRole('button', { name: '发 布' }).click();
  await page.getByRole('button', { name: '确认发布' }).click();
  const log = page.getByRole('dialog', { name: /canary-v1 部署日志/ });
  await expect(log).toContainText('灰度健康检查失败，已清理候选域', {
    timeout: 10_000,
  });
  expect(submissions).toEqual([
    expect.objectContaining({
      async: true,
      envType: 'canary',
      projectId: 71,
      tag,
    }),
  ]);
});
