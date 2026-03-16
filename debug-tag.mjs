import { chromium } from '@playwright/test';

const BASE = 'https://diega.github.io/go-ethereum-classic';

async function checkVersions(page, label) {
  await page.waitForTimeout(2000);
  const state = await page.evaluate(() => ({
    url: location.pathname,
    versions: Array.from(document.querySelectorAll('.md-source__fact--version')).map(e => e.textContent),
    hrefs: Array.from(document.querySelectorAll('a.md-source')).map(a => a.href),
    sessionKeys: Object.keys(Object.fromEntries(
      Array.from({length: sessionStorage.length}, (_, i) => [sessionStorage.key(i), sessionStorage.getItem(sessionStorage.key(i))])
    )).filter(k => k.includes('__source')),
  }));
  console.log(`\n${label}`);
  console.log(`  URL: ${state.url}`);
  console.log(`  Tags: ${JSON.stringify(state.versions)}`);
  console.log(`  Links: ${JSON.stringify(state.hrefs)}`);
  return state;
}

(async () => {
  const browser = await chromium.launch();
  // Use fresh context (no sessionStorage from previous runs)
  const context = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  const page = await context.newPage();

  // Inject early observer to detect any flash
  await page.addInitScript(() => {
    window.__versionHistory = [];
    const origSet = Object.getOwnPropertyDescriptor(Element.prototype, 'textContent').set;
    // Can't easily intercept textContent, so use MutationObserver on document
    new MutationObserver(() => {
      document.querySelectorAll('.md-source__fact--version').forEach((el, i) => {
        const last = window.__versionHistory[window.__versionHistory.length - 1];
        if (!last || last.text !== el.textContent || last.index !== i) {
          window.__versionHistory.push({
            time: performance.now().toFixed(0),
            index: i,
            text: el.textContent,
          });
        }
      });
    }).observe(document.documentElement, { childList: true, subtree: true, characterData: true });
  });

  // Test 1: Fresh load of 1.17.1 (no sessionStorage)
  await page.goto(`${BASE}/1.17.1/`, { waitUntil: 'networkidle' });
  await checkVersions(page, '=== Test 1: Fresh load 1.17.1 (no cache) ===');
  let history = await page.evaluate(() => window.__versionHistory);
  console.log(`  Version history (flash detection): ${JSON.stringify(history)}`);

  // Test 2: Navigate to 1.16.8
  await page.goto(`${BASE}/1.16.8/`, { waitUntil: 'networkidle' });
  await checkVersions(page, '=== Test 2: Navigate to 1.16.8 ===');
  history = await page.evaluate(() => window.__versionHistory);
  console.log(`  Version history: ${JSON.stringify(history)}`);

  // Test 3: Navigate back to 1.17.1 (now has sessionStorage from test 1)
  await page.goto(`${BASE}/1.17.1/`, { waitUntil: 'networkidle' });
  await checkVersions(page, '=== Test 3: Back to 1.17.1 (with cache) ===');
  history = await page.evaluate(() => window.__versionHistory);
  console.log(`  Version history: ${JSON.stringify(history)}`);

  // Test 4: Click version selector to 1.16.8
  await page.evaluate(() => {
    window.__versionHistory = [];
    const links = document.querySelectorAll('.md-version__link');
    for (const link of links) {
      if (link.textContent.trim() === '1.16.8') { link.click(); return; }
    }
  });
  await checkVersions(page, '=== Test 4: Click selector to 1.16.8 ===');
  history = await page.evaluate(() => window.__versionHistory);
  console.log(`  Version history: ${JSON.stringify(history)}`);

  // Test 5: Click back to 1.17.1
  await page.evaluate(() => {
    window.__versionHistory = [];
    const links = document.querySelectorAll('.md-version__link');
    for (const link of links) {
      if (link.textContent.trim() === '1.17.1') { link.click(); return; }
    }
  });
  await checkVersions(page, '=== Test 5: Click selector to 1.17.1 ===');
  history = await page.evaluate(() => window.__versionHistory);
  console.log(`  Version history: ${JSON.stringify(history)}`);

  await browser.close();
  console.log('\nDone!');
})();
