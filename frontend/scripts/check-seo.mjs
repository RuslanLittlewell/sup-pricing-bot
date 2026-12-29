import { readFileSync } from 'node:fs';
import { strict as assert } from 'node:assert';

const read = file => readFileSync(new URL('../dist/' + file, import.meta.url), 'utf8');
const site = 'https://surpricebot.com';
const sitemap = read('sitemap-0.xml');
const llms = read('llms.txt');
const pages = new Set([...sitemap.matchAll(/<loc>(.*?)<\/loc>/g)].map(m => m[1]));
assert.equal(pages.size, 27);
assert(read('robots.txt').includes('User-agent: OAI-SearchBot'));
assert(read('sitemap-index.xml').includes(site + '/sitemap-0.xml'));
const titles = new Set();
const descriptions = new Set();
for (const url of pages) {
  const path = new URL(url).pathname;
  const lang = path.match(/^\/(ru|pl)\//)?.[1] ?? 'en';
  const base = path.replace(/^\/(ru|pl)\//, '/');
  const html = read(path.slice(1) + 'index.html');
  assert(html.includes(`<html lang="${lang}"`), url);
  assert(html.includes(`rel="canonical" href="${url}"`), url);
  assert(!html.includes('noindex'), url);
  assert(llms.includes('(' + url + ')'), url);
  assert.equal((html.match(/<h1[ >]/g) || []).length, 1, url);
  const title = html.match(/<title>(.+?)<\/title>/)?.[1];
  const description = html.match(/<meta name="description" content="([^"]+)"/)?.[1];
  assert(title && description && !titles.has(title) && !descriptions.has(description), url);
  titles.add(title);
  descriptions.add(description);
  for (const l of ['en','pl','ru','x-default']) {
    const target = site + (l === 'ru' || l === 'pl' ? '/' + l : '') + base;
    assert(pages.has(target) && html.includes(`hreflang="${l}" href="${target}"`), url);
  }
  for (const [, href] of html.matchAll(/<a [^>]*href="(\/[^"]*)"/g)) {
    assert(pages.has(site + href.split('#')[0]), url + ' -> ' + href);
  }
  const schema = [...html.matchAll(/<script type="application\/ld\+json"[^>]*>(.*?)<\/script>/gs)].map(m => JSON.parse(m[1]));
  const type = key => schema.find(obj => obj['@type'] === key);
  assert(type('WebSite') && type('Organization'), url);
  if (base === '/') {
    assert(type('SoftwareApplication'), url);
    const faq = type('FAQPage').mainEntity;
    assert.equal(faq.length, 11);
    const text = html.replace(/<script\b[^>]*>.*?<\/script>/gs,'').replaceAll('&amp;', '&').replaceAll('&#x27;',"'");
    for (const item of faq) assert(text.includes(item.acceptedAnswer.text), item.name);
    assert.equal((html.match(/<img [^>]*src="\/images\/promo-/g) || []).length, 6);
    for (const page of pages) {
      const route = new URL(page).pathname;
      if (route !== path && (route.match(/^\/(ru|pl)\//)?.[1] ?? 'en') === lang)
        assert(html.includes(`href="${route}"`), route);
    }
  } else {
    assert.equal(type('WebPage').url, url);
    assert.equal(type('WebPage').inLanguage, lang);
  }
}
console.log('SEO checks passed for all ' + pages.size + ' pages.');
