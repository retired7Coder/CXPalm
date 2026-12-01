// Isolated browser UI regression for Antigravity multi-provider workflow.
const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');

async function main() {
  const browser = await chromium.launch({
    headless: true,
    ...(process.env.CXPALM_TEST_BROWSER ? { executablePath: process.env.CXPALM_TEST_BROWSER } : {}),
  });
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  const page = await context.newPage();
  const errors = [];
  page.on('pageerror', err => errors.push(err.message));
  page.on('dialog', dialog => dialog.accept());

  const origin = 'https://cxpalm.test';
  const sent = [];
  let createdProvider = '';
  let socketRef = null;
  let seq = 0;

  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    if (url.origin !== origin) return route.abort();
    const map = {
      '/cxpalm/': ['index.html', 'text/html; charset=utf-8'],
      '/cxpalm/assets/control-v1.css': ['control-v1.css', 'text/css; charset=utf-8'],
      '/cxpalm/assets/app-v1.mjs': ['app-v1.mjs', 'application/javascript; charset=utf-8'],
      '/cxpalm/assets/protocol-v1.mjs': ['protocol-v1.mjs', 'application/javascript; charset=utf-8'],
      '/cxpalm/assets/markdown-v1.mjs': ['markdown-v1.mjs', 'application/javascript; charset=utf-8'],
      '/cxpalm/assets/marked-vendor.mjs': ['marked-vendor.mjs', 'application/javascript; charset=utf-8'],
      '/cxpalm/assets/purify-vendor.mjs': ['purify-vendor.mjs', 'application/javascript; charset=utf-8'],
      '/cxpalm/assets/icon.svg': ['icon.svg', 'image/svg+xml'],
    };
    if (url.pathname === '/api/v1/browser/session') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ device: { id: 'agv-ui-device', expires: Math.floor(Date.now() / 1000) + 3600 }, version: '0.0.16' }),
      });
    }
    const target = map[url.pathname];
    if (!target) return route.fulfill({ status: 404, body: 'not found' });
    const body = await fs.readFile(path.join(__dirname, target[0]));
    return route.fulfill({
      status: 200,
      contentType: target[1],
      headers: {
        'Content-Security-Policy': "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob: data:; connect-src 'self' wss:; font-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'",
      },
      body,
    });
  });

  await page.routeWebSocket('wss://cxpalm.test/api/v1/ws', ws => {
    socketRef = ws;
    setTimeout(() => ws.send(JSON.stringify({
      type: 'hello',
      data: {
        version: '0.0.16',
        device: 'agv-ui-device',
        providers: [
          { id: 'codex', name: 'Codex', available: true, ownership: 'desktop-owner' },
          { id: 'antigravity', name: 'Antigravity', available: true, ownership: 'gateway-managed-acp' },
        ],
        capabilities: [
          'providers.multi', 'chat.steer.turn', 'chat.attachments', 'chat.notifications',
          'sessions.browse', 'sessions.subscribe', 'chat.subscribe', 'chat.delta',
          'chat.item', 'chat.history', 'chat.read', 'notifications.subscribe',
          'chat.send', 'chat.steer', 'chat.stop', 'chat.approve', 'chat.catalog',
          'chat.settings', 'sessions.create', 'sessions.create.settings', 'sessions.rename',
        ],
      },
    })), 10);

    const codexSession = () => ({
      id: 'codex-only-1',
      provider: 'codex',
      title: 'Codex 专属会话',
      cwd: '/workspace/codex',
      projectId: 'proj-codex',
      projectName: 'Codex Repo',
      status: 'completed',
      live: true,
      updated: Math.floor(Date.now() / 1000),
    });

    const agvSession = () => ({
      id: 'agv:test-1',
      provider: 'antigravity',
      capabilities: { send: true, steer: true, queue: false, stop: true, approve: true, goal: false, compact: false, nativeReadSync: false },
      title: 'Antigravity 浏览器测试会话',
      cwd: '/workspace/demo',
      projectId: 'proj-agv',
      projectName: 'Demo Workspace',
      status: 'waiting',
      live: true,
      updated: Math.floor(Date.now() / 1000),
    });

    const agvState = (withApproval = true) => ({
      type: 'chat.state',
      data: {
        id: 'agv:test-1',
        provider: 'antigravity',
        capabilities: { send: true, steer: true, queue: false, stop: true, approve: true, goal: false, compact: false, nativeReadSync: false },
        connected: true,
        sequence: ++seq,
        nativeSyncedAtMs: Date.now(),
        snapshot: {
          id: 'agv:test-1',
          provider: 'antigravity',
          capabilities: { send: true, steer: true, queue: false, stop: true, approve: true, goal: false, compact: false, nativeReadSync: false },
          threadRuntimeStatus: { type: withApproval ? 'active' : 'idle' },
          controls: { model: 'gemini-pro', effort: 'high', mode: 'default', permission: 'acp', revision: 'rev-1' },
          latestModel: 'gemini-pro',
          latestReasoningEffort: 'high',
          turns: [{
            turnId: 'agv-turn-1',
            status: withApproval ? 'inProgress' : 'completed',
            startedAtMs: Date.now() - 4000,
            items: [
              { id: 'u1', type: 'userMessage', text: '测试 Antigravity ACP 流程' },
              { id: 'r1', type: 'reasoning', summary: 'Checking workspace files' },
              { id: 'a1', type: 'agentMessage', text: '来自 Antigravity 的安全回复。', status: withApproval ? 'inProgress' : 'completed' },
            ],
          }],
          requests: withApproval ? [{
            id: 'acp-perm:42',
            method: 'acp/session/request_permission',
            params: {
              title: 'Run go test ./...',
              command: 'go test ./...',
              availableDecisions: ['accept', 'allow_always', 'acceptForSession', 'decline', 'cancel'],
            },
          }] : [],
        },
      },
    });

    ws.onMessage(raw => {
      const q = JSON.parse(String(raw));
      sent.push(q);
      if (q.method === 'notifications.subscribe') {
        ws.send(JSON.stringify({ id: q.id, type: 'result', data: { events: [], cursor: 'c1', scope: 'opted_in_chats' } }));
      } else if (q.method === 'sessions.browse') {
        const items = q.provider === 'antigravity'
          ? (createdProvider === 'antigravity' ? [agvSession()] : [])
          : [codexSession()];
        ws.send(JSON.stringify({
          id: q.id,
          type: 'result',
          data: {
            observedAtMs: Date.now(),
            items,
            projects: [{ id: 'proj-agv', name: 'Demo Workspace' }],
            hasMore: false,
            sync: { total: items.length, checked: items.length, live: items.length, scanning: false },
          },
        }));
      } else if (q.method === 'sessions.subscribe') {
        ws.send(JSON.stringify({ id: q.id, type: 'result', data: { subscribed: true } }));
      } else if (q.method === 'sessions.create') {
        createdProvider = q.provider || 'codex';
        ws.send(JSON.stringify({
          id: q.id,
          type: 'result',
          data: { id: q.id, status: 'confirmed', result: { id: 'agv:test-1', provider: createdProvider, desktopReady: true } },
        }));
      } else if (q.method === 'chat.subscribe') {
        ws.send(JSON.stringify({ id: q.id, type: 'result', data: { subscribed: true } }));
        ws.send(JSON.stringify(agvState(true)));
      } else if (q.method === 'chat.history') {
        ws.send(JSON.stringify({ id: q.id, type: 'result', data: { turns: [], questions: [], offset: 0, total: 1, hasMore: false, source: 'antigravity-acp' } }));
      } else if (q.method === 'chat.catalog') {
        ws.send(JSON.stringify({ id: q.id, type: 'result', data: { models: [{ id: 'gemini-pro', name: 'Gemini Pro', efforts: ['low', 'high'] }], skills: [], source: 'Antigravity ACP' } }));
      } else if (q.method === 'chat.approve') {
        ws.send(JSON.stringify({ id: q.id, type: 'result', data: { id: q.id, status: 'confirmed', result: { approved: true, requestId: q.requestId, decision: q.decision } } }));
        ws.send(JSON.stringify(agvState(false)));
      }
    });
  });

  try {
    await page.goto(origin + '/cxpalm/');
    await page.locator('#provider-codex').waitFor({ state: 'visible' });
    // Default Codex tab must show only Codex sessions and hide Antigravity Remote Control card.
    await page.locator('.session-item[data-thread="codex-only-1"]').waitFor();
    assert.equal(await page.locator('#antigravity-remote-card').isHidden(), true, 'Remote Control card must be hidden in Codex tab');

    // Switch to Antigravity tab -> Codex session disappears, Remote Control card appears.
    await page.locator('#provider-antigravity').click();
    await page.locator('#antigravity-remote-card').waitFor({ state: 'visible' });
    assert.equal(await page.locator('#open-antigravity-remote').getAttribute('href'), 'https://antigravity.google.com');
    assert.equal(await page.locator('.session-item[data-thread="codex-only-1"]').count(), 0, 'Codex session leaked into Antigravity tab');

    // New chat in Antigravity tab defaults to antigravity provider.
    await page.locator('#new-chat').click();
    assert.equal(await page.locator('#new-provider').inputValue(), 'antigravity');
    const note = await page.locator('#new-provider-note').innerText();
    assert.match(note, /agy acp/);
    await page.locator('#new-project').selectOption('proj-agv');
    await page.locator('#create-chat').click();

    // Verify AGY badge appears in Antigravity tab and Codex session stays isolated.
    await page.locator('.session-item[data-thread="agv:test-1"] .provider-badge').filter({ hasText: 'AGY' }).waitFor();
    assert.equal(await page.locator('.session-item[data-thread="codex-only-1"]').count(), 0);
    await page.locator('.message-head').filter({ hasText: 'Antigravity' }).waitFor();
    await page.locator('#turn-running').filter({ hasText: 'Antigravity 正在工作' }).waitFor();

    // Verify ACP permission card renders only allowlisted buttons (accept/decline/cancel), never permanent/session grant.
    const buttons = await page.locator('#approvals button').allInnerTexts();
    assert.deepEqual(buttons, ['仅批准这一次', '拒绝', '取消请求']);
    assert.equal(await page.locator('#permission-button').isHidden(), true, 'Codex permission button should be hidden for Antigravity ACP');
    assert.equal(await page.locator('#plan-button').isHidden(), true, 'Codex goal/plan button should be hidden when unsupported');

    // Approve once and confirm chat.approve is sent and card clears.
    await page.locator('#approvals button', { hasText: '仅批准这一次' }).click();
    await page.waitForFunction(() => document.querySelectorAll('#approvals button').length === 0);
    assert.equal(createdProvider, 'antigravity');
    assert(sent.some(q => q.method === 'chat.approve' && q.requestId === 'acp-perm:42' && q.decision === 'accept'));
    assert.deepEqual(errors, []);
    console.log('Antigravity Web UI Chromium checks passed: provider selector, AGY badge, Antigravity transcript/timer, scoped ACP approval (no allow_always), capability gating.');
  } finally {
    await browser.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exitCode = 1;
});
