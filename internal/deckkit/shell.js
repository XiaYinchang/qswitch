// The switcher every tool of the suite carries: ⌘J (Ctrl+J), or a click on the
// tool's own name, lists what waits, the other tools with their state, and finds
// things in all of them. Kept in the Deck repository (kit/); change it there.
//
//   <link rel="stylesheet" href="/deck/theme.css">
//   <script src="/deck/shell.js" defer></script>
//   <button data-deck>…the tool's icon and name…</button>
//
// data-k on the script tag also takes ⌘K, for a tool that has no use for it. A
// page can add its own commands: window.deckCommands = () => [{ title, hint, run }].
// The first four show at once, all of them can be searched for.
(() => {
  'use strict';

  const line = (...paths) => paths;
  const LOOK = {
    deck: ['#5e5ce6', line('M4 4h7v7H4zM13 4h7v7h-7zM4 13h7v7H4zM13 13h7v7h-7z')],
    agentdeck: ['#4f6bed', line('M3 6.5A2.5 2.5 0 0 1 5.5 4h13A2.5 2.5 0 0 1 21 6.5v11a2.5 2.5 0 0 1-2.5 2.5h-13A2.5 2.5 0 0 1 3 17.5z', 'M7 10l3 2.5L7 15M13 15h4')],
    maildeck: ['#2f7fe0', line('M3 7.5A2.5 2.5 0 0 1 5.5 5h13A2.5 2.5 0 0 1 21 7.5v9a2.5 2.5 0 0 1-2.5 2.5h-13A2.5 2.5 0 0 1 3 16.5z', 'M4 7.5l8 5.5 8-5.5')],
    contentdeck: ['#d0447f', line('M4 20l1-4L16.5 4.5a2.1 2.1 0 0 1 3 3L8 19l-4 1zM14.5 6.5l3 3')],
    traildeck: ['#1d9a5f', line('M12 21s6.5-5.7 6.5-11a6.5 6.5 0 1 0-13 0c0 5.3 6.5 11 6.5 11z', 'M12 7.7a2.3 2.3 0 1 0 0 4.6 2.3 2.3 0 0 0 0-4.6')],
    bookvault: ['#a96f1a', line('M5 4.5h10.5A2.5 2.5 0 0 1 18 7v12.5H7.5A2.5 2.5 0 0 1 5 17V4.5z', 'M5 17a2.5 2.5 0 0 1 2.5-2.5H18')],
    qswitch: ['#0d8a94', line('M4 8h14M15 5l3 3-3 3M20 16H6M9 13l-3 3 3 3')],
    accounts: ['#7a4fe0', line('M3 7.5A2.5 2.5 0 0 1 5.5 5h13A2.5 2.5 0 0 1 21 7.5v9a2.5 2.5 0 0 1-2.5 2.5h-13A2.5 2.5 0 0 1 3 16.5z', 'M3 10h18M7 15h3')],
    computedeck: ['#d65f22', line('M6 8a2 2 0 0 1 2-2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2zM10 10h4v4h-4z', 'M9 3v3M15 3v3M9 18v3M15 18v3M3 9h3M3 15h3M18 9h3M18 15h3')],
    opsdeck: ['#cf3f4a', line('M3 12h4l2.5-6 4 12 2.5-6H21')],
    playground: ['#8a55d6', line('M11 4l1.9 5.1L18 11l-5.1 1.9L11 18l-1.9-5.1L4 11l5.1-1.9zM18.5 16.5v3M17 18h3')],
    workdeck: ['#5e5ce6', line('M4 7.5A2.5 2.5 0 0 1 6.5 5h11A2.5 2.5 0 0 1 20 7.5v9a2.5 2.5 0 0 1-2.5 2.5h-11A2.5 2.5 0 0 1 4 16.5z', 'M8 12l2.5 2.5L16 9')],
    netbird: ['#e07a1f', line('M6 9.7a2.3 2.3 0 1 0 0 4.6 2.3 2.3 0 0 0 0-4.6M17.5 3.7a2.3 2.3 0 1 0 0 4.6 2.3 2.3 0 0 0 0-4.6M17.5 15.7a2.3 2.3 0 1 0 0 4.6 2.3 2.3 0 0 0 0-4.6', 'M8.1 11l7.3-4M8.1 13l7.3 4')],
    sshgw: ['#5b6472', line('M8 11a4 4 0 1 0 0 8 4 4 0 0 0 0-8', 'M11 12l8.5-8.5M16 7l2.5 2.5M13.5 9.5l2 2')],
    mailhost: ['#5b6472', line('M12 8.5a3.5 3.5 0 1 0 0 7 3.5 3.5 0 0 0 0-7', 'M15.5 8.5v5a2.3 2.3 0 0 0 4.5.6V12a8 8 0 1 0-3.2 6.4')],
  };
  const PLAIN = {
    search: line('M11 4.5a6.5 6.5 0 1 0 0 13 6.5 6.5 0 0 0 0-13', 'M16 16l4.5 4.5'),
    plus: line('M12 5v14M5 12h14'),
    command: line('M9 6l6 6-6 6'),
    ask: line('M4 6.5A2.5 2.5 0 0 1 6.5 4h11A2.5 2.5 0 0 1 20 6.5v7a2.5 2.5 0 0 1-2.5 2.5H11l-4.5 4v-4A2.5 2.5 0 0 1 4 13.5z', 'M10 8.4a2 2 0 1 1 2.6 2.1c-.4.2-.6.5-.6.9M12 13.3v.01'),
    done: line('M5 12.5l4.5 4.5L19 7.5'),
    signin: line('M14 4h4a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2h-4', 'M4 12h11M11 8l4 4-4 4'),
  };

  // --- What can be tested without a page -----------------------------------------

  function matches(query, text) {
    const all = text.toLowerCase();
    return query.toLowerCase().split(/\s+/).every((t) => all.includes(t));
  }

  function ago(at, now = Date.now()) {
    const m = Math.floor((now / 1000 - at) / 60);
    if (m < 1) return '刚刚';
    if (m < 60) return `${m} 分钟前`;
    if (m < 1440) return `${Math.floor(m / 60)} 小时前`;
    if (m < 43200) return `${Math.floor(m / 1440)} 天前`;
    const d = new Date(at * 1000);
    return `${d.getFullYear() === new Date(now).getFullYear() ? '' : d.getFullYear() + ' 年 '}${d.getMonth() + 1} 月 ${d.getDate()} 日`;
  }

  // when says since when something waits, or how its deadline stands.
  function when(item, now = Date.now()) {
    if (!item.at) return '';
    if (!item.due) return ago(item.at, now);
    const day = (ms) => { const d = new Date(ms); return Date.UTC(d.getFullYear(), d.getMonth(), d.getDate()) / 864e5; };
    const left = day(item.at * 1000) - day(now);
    if (item.at * 1000 < now) return left < 0 ? `逾期 ${-left} 天` : '已到期';
    return left === 0 ? '今天到期' : left === 1 ? '明天到期' : `${left} 天后到期`;
  }

  const pressing = (item, now = Date.now()) => !!item.urgent || !!item.due && item.at * 1000 < now;

  // joins says whether a browser that got into the tool by its older sign-in passes
  // by Deck now, to have the switcher as well. That loads the page anew: only one
  // that nobody has touched yet, once a day, and not inside of an app.
  function joins({ error, touched, last, now, agent }) {
    return error?.status === 401 && error.join === true && !touched && !(now - last < 864e5) && !/; wv\)/.test(agent) && /Safari\/|Firefox\//.test(agent);
  }

  // fill puts what is handed over where it goes in the address of a form. What does
  // not fit says so.
  const FITS = 20000;
  function fill(url, gift) {
    return url.replace(/\{(title|text|url)\}/g, (_, part) => {
      const all = [...(gift[part] || '')];
      return encodeURIComponent(all.slice(0, FITS).join('') + (all.length > FITS ? '…（后面的没有带过来）' : ''));
    });
  }

  // takers lists what other tools can make of a line, a note or a page.
  function takers(home, gift, here) {
    return home.apps.filter((a) => a.id !== here && a.state !== 'down').flatMap((a) => (a.takes || []).filter((t) => !t.link || gift.url)
      .map((t, n) => ({ key: `take:${a.id}:${n}`, app: a.id, title: t.label, detail: a.name, href: fill(t.url, gift) })));
  }

  // asks says whether a line reads like a question to have answered, and not like
  // something to note down. It only decides what comes first: both are always there.
  function asks(q) {
    if (q.length < 3 || /https?:\/\//.test(q)) return false;
    if (/[?？]\s*$/.test(q)) return true;
    if (/^(记得|提醒|别忘|问|跟|找|让|给|约|查一下|确认)/.test(q) || /(问一下|问问|确认一下|提醒我)/.test(q)) return false;
    if (/(吗|呢|什么|谁|几[点个件封天次])$/.test(q) || /^(为什么|怎么|谁|是不是|有没有)/.test(q)) return true;
    // With an hour in it, it is about something that will be.
    return !/([\d一二两三四五六七八九十]点|\d[:：]\d\d)/.test(q) && /(哪些|哪个|哪天|哪几|哪里|哪儿|多少|什么时候|有什么|有几|还剩|还差|是什么|是谁)/.test(q);
  }

  // steps are the rows of what can be done about an answer.
  function steps(talk) {
    return talk.steps.map((s, n) => {
      const r = { key: 'step:' + n, app: s.app, title: s.title, detail: s.detail, press: s.label };
      if (s.kind === 'open') return { ...r, href: s.url };
      if (s.state === 'done') return { ...r, icon: 'done', app: '', title: s.said, detail: '', press: s.undo ? '撤销' : '', undo: s.undo && s };
      return { ...r, detail: s.problem || s.detail, busy: s.state === 'busy', tone: s.problem ? 'bad' : '', settle: s.state === 'busy' ? null : s };
    });
  }

  // rows is what the switcher shows for a query: a list of groups of rows. With a
  // gift it shows where that can go.
  function rows({ query, home, found, commands, here, gift, read, talk, last }) {
    const q = query.trim();
    if (gift) {
      const to = !home ? [] : [
        here === 'deck' ? null : { key: 'capture', app: 'deck', title: '收进收件箱', detail: 'Deck', capture: gift.url && !gift.own ? `${gift.title} ${gift.url}` : gift.title },
        gift.url && !gift.kept ? { key: 'keep', app: 'deck', title: '存进资料', detail: 'Deck', href: fill(home.url + '?title={title}&url={url}', gift) } : null,
        ...takers(home, gift, here),
      ].filter((r) => r && (!q || matches(q, `${r.title} ${r.detail}`)));
      return to.length ? [{ title: '', rows: to }] : [];
    }
    if (talk && !q) return talk.steps?.length ? [{ title: '接下来', rows: steps(talk) }] : [];
    const apps = home ? home.apps : [];
    const name = Object.fromEntries(apps.map((a) => [a.id, a.name]));
    name.deck ||= 'Deck';
    const tool = (a) => ({ key: 'app:' + a.id, app: a.id, title: a.name, detail: a.state === 'down' ? '暂时连不上' : a.status || a.what, tone: a.state === 'down' ? 'bad' : a.tone, badge: a.badge, href: a.url, here: a.id === here });
    const item = (i) => ({ key: `item:${i.app}:${i.id}`, app: i.app, title: i.title, detail: [i.app !== 'deck' && name[i.app], i.detail].filter(Boolean).join(' · '), side: when(i), tone: pressing(i) ? 'warn' : '', href: i.url });
    const command = (c, n) => ({ key: 'cmd:' + n, icon: 'command', title: c.title, side: c.hint, run: c.run });
    const items = home ? home.items : [];
    const own = home ? { id: 'deck', name: 'Deck', what: '首页、待办、日程与收件箱', url: home.url, state: 'ok', keywords: '首页 工作台 home' } : null;
    const tools = own ? [own, ...apps] : apps;
    if (!q) {
      return [
        { title: '', rows: last ? [{ key: 'again', icon: 'ask', title: last.q, detail: '刚才问的', again: true }] : [] },
        { title: '等你处理', rows: items.slice(0, 5).map(item), more: items.length > 5 ? `另有 ${items.length - 5} 项` : '' },
        { title: '工具', rows: tools.map(tool) },
        { title: '这一页', rows: commands.slice(0, 4).map(command) },
      ].filter((g) => g.rows.length);
    }
    const waiting = items.filter((i) => matches(q, `${i.title} ${i.detail || ''} ${name[i.app]}`)).slice(0, 5);
    // What waits is listed as such and not once more among the results.
    const hits = (found && found.query === q ? found.hits : []).filter((h) => !waiting.some((i) => i.app === h.app && i.url === h.url));
    const question = home?.asks ? { key: 'ask', icon: 'ask', title: talk ? '接着问' : '问一句', detail: 'Deck 看过各个工具以后回答', ask: q } : null;
    const first = question && (talk || asks(q));
    const groups = [
      { title: '', rows: first ? [question] : [] },
      { title: '工具', rows: tools.filter((a) => matches(q, `${a.name} ${a.what} ${a.keywords || ''}`)).map(tool) },
      { title: '这一页', rows: commands.map(command).filter((c) => matches(q, c.title)) },
      { title: '等你处理', rows: waiting.map(item) },
    ];
    // Who answers late stands below those that are shown already.
    for (const id of new Set([...(found?.order || []), 'deck', ...apps.map((a) => a.id)])) {
      const of = hits.filter((h) => h.app === id);
      if (of.length) groups.push({ title: name[id], rows: of.map((h, n) => ({ key: `hit:${id}:${n}`, app: id, title: h.title, detail: [h.kind, h.detail].filter(Boolean).join(' · '), side: h.at ? ago(h.at) : '', href: h.url })) });
    }
    // A line that says when can become an action or an event right away.
    const plan = read && read.query === q && read.kind ? { key: 'make', app: 'deck', title: read.kind === 'event' ? '加进日程' : '建成事项', detail: `${read.when}「${read.title}」`, make: true, capture: q } : null;
    if (home) groups.push({ title: '用这句话', rows: [...(plan ? [plan] : []), { key: 'capture', app: 'deck', title: '收进收件箱', detail: 'Deck', capture: q }, ...takers(home, { title: q, url: q.match(/https?:\/\/\S+/)?.[0] }, ''), ...(question && !first ? [question] : [])] });
    return groups.filter((g) => g.rows.length);
  }

  // later adds what has come since to the results that are shown.
  function later(before, query, got) {
    const order = [...new Set([...(before?.query === query && before.order || []), ...got.hits.map((h) => h.app)])];
    return { query, ...got, order };
  }

  if (typeof module !== 'undefined' && module.exports) { module.exports = { matches, ago, when, rows, fill, later, joins, asks, steps }; return; }

  // --- The page ------------------------------------------------------------------------

  const script = document.currentScript;
  const root = new URL('.', script.src).pathname; // "/deck/" or "/ops/deck/"
  const here = script.dataset.app || '';
  const mac = /Mac|iPhone|iPad/.test(navigator.platform);

  function el(tag, props, ...children) {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(props || {})) {
      if (v === undefined || v === null || v === false) continue;
      if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
      else if (k in e && k !== 'list') e[k] = v;
      else e.setAttribute(k, v === true ? '' : v);
    }
    e.append(...children.flat().filter((c) => c !== null && c !== undefined && c !== ''));
    return e;
  }
  function drawing(paths, size) {
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    for (const [k, v] of Object.entries({ viewBox: '0 0 24 24', width: size, height: size, fill: 'none', stroke: 'currentColor', 'stroke-width': 1.8, 'stroke-linecap': 'round', 'stroke-linejoin': 'round', 'aria-hidden': 'true' })) svg.setAttribute(k, v);
    for (const d of paths) {
      const p = document.createElementNS('http://www.w3.org/2000/svg', 'path');
      p.setAttribute('d', d);
      svg.append(p);
    }
    return svg;
  }
  // icon draws the tile of a tool, the same everywhere.
  function icon(id, size = 28) {
    const [color, paths] = LOOK[id] || ['#5b6472', PLAIN.command];
    const box = el('span', { className: 'dk-icon' }, drawing(paths, Math.round(size * .62)));
    box.style.cssText = `display:inline-grid;place-items:center;flex:none;width:${size}px;height:${size}px;border-radius:${Math.round(size * .27)}px;color:#fff;background:${color}`;
    return box;
  }

  async function ask(name, options) {
    const res = await fetch(root + name, { credentials: 'same-origin', cache: 'no-store', ...options });
    const body = await res.json().catch(() => null);
    if (!res.ok) throw Object.assign(new Error(body?.error || `没有成功（${res.status}）`), { status: res.status, join: body?.join });
    return body;
  }

  const CSS = `
:host { all: initial; color-scheme: inherit; }
* { box-sizing: border-box; }
dialog { font: 13px/1.5 var(--dk-font); color: var(--dk-fg); background: var(--dk-raised); border: 0; padding: 0; margin: 12vh auto auto; width: min(620px, calc(100vw - 24px)); max-height: min(560px, 76vh); border-radius: 14px; box-shadow: var(--dk-shadow); overflow: hidden; }
dialog[open] { display: flex; flex-direction: column; animation: in .14s cubic-bezier(.2,.8,.2,1); }
dialog::backdrop { background: var(--dk-overlay); }
@keyframes in { from { opacity: 0; transform: translateY(-6px) scale(.985); } }
@media (prefers-reduced-motion: reduce) { dialog[open] { animation: none; } }
.top { display: flex; align-items: center; gap: 10px; padding: 0 16px; border-bottom: 1px solid var(--dk-line); color: var(--dk-fg3); }
input { flex: 1; min-width: 0; height: 50px; border: 0; outline: 0; background: none; color: var(--dk-fg); font: 15px var(--dk-font); }
input::placeholder { color: var(--dk-fg3); }
input::-webkit-search-cancel-button { display: none; }
.busy { width: 14px; height: 14px; border-radius: 50%; border: 2px solid var(--dk-line2); border-top-color: var(--dk-accent); animation: spin .7s linear infinite; visibility: hidden; }
.busy.on { visibility: visible; }
@keyframes spin { to { transform: rotate(1turn); } }
.list { overflow-y: auto; overscroll-behavior: contain; padding: 6px; scrollbar-width: thin; scrollbar-color: var(--dk-line2) transparent; }
h3 { margin: 0; padding: 10px 10px 4px; font: 500 11px/16px var(--dk-font); color: var(--dk-fg3); display: flex; justify-content: space-between; }
.row { display: flex; align-items: center; gap: 11px; min-height: 42px; padding: 5px 10px; border-radius: 8px; color: inherit; text-decoration: none; cursor: pointer; scroll-margin: 34px 0 6px; }
.row.on { background: var(--dk-hover); }
.row:active { background: var(--dk-active); }
.glyph { display: grid; place-items: center; flex: none; width: 28px; height: 28px; border-radius: 8px; background: var(--dk-sunken); color: var(--dk-fg2); }
.text { flex: 1; min-width: 0; display: flex; flex-direction: column; }
.title, .detail { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.title { font-weight: 500; }
.detail { color: var(--dk-fg3); font-size: 12px; line-height: 17px; }
.detail.warn { color: var(--dk-warn); } .detail.bad { color: var(--dk-danger); }
.side { flex: none; color: var(--dk-fg3); font-size: 12px; }
.side.warn { color: var(--dk-warn); }
.badge { flex: none; min-width: 20px; padding: 0 6px; border-radius: 10px; background: var(--dk-accent-soft); color: var(--dk-accent-text); font-size: 11px; font-weight: 600; line-height: 20px; text-align: center; font-variant-numeric: tabular-nums; }
.tools { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 0 4px; }
.said { padding: 10px 10px 6px; display: grid; gap: 8px; }
.said q { quotes: none; color: var(--dk-fg3); font-size: 12px; overflow-wrap: anywhere; }
.said p { margin: 0; font-size: 14px; line-height: 1.6; overflow-wrap: anywhere; user-select: text; cursor: text; }
.said .bad { color: var(--dk-danger); }
.said ul { margin: 0; padding: 0 0 0 18px; display: grid; gap: 4px; font-size: 14px; line-height: 1.6; overflow-wrap: anywhere; user-select: text; cursor: text; }
.press { flex: none; display: flex; align-items: center; gap: 6px; padding: 3px 10px; border: 1px solid var(--dk-line2); border-radius: 6px; background: var(--dk-raised); font-size: 12px; font-weight: 500; line-height: 18px; }
.row.on .press { border-color: var(--dk-accent); color: var(--dk-accent-text); }
.press .busy { visibility: visible; width: 11px; height: 11px; }
.doing { display: flex; align-items: center; gap: 8px; color: var(--dk-fg2); }
.doing .busy { visibility: visible; flex: none; }
.gift { padding: 8px 10px 6px; color: var(--dk-fg2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.note { padding: 18px 10px; color: var(--dk-fg3); text-align: center; }
.note.bad { color: var(--dk-danger); }
.foot { display: flex; gap: 14px; padding: 8px 16px; border-top: 1px solid var(--dk-line); color: var(--dk-fg3); font-size: 11px; }
kbd { font: inherit; padding: 0 4px; border: 1px solid var(--dk-line2); border-radius: 4px; margin-right: 4px; }
.toast { position: fixed; left: 50%; bottom: 26px; transform: translateX(-50%); padding: 9px 14px; border-radius: 9px; font: 13px var(--dk-font); color: var(--dk-bg); background: var(--dk-fg); box-shadow: var(--dk-shadow); z-index: 2147483647; }
.toast button { margin-left: 12px; padding: 0; border: 0; background: none; color: inherit; font: 500 13px var(--dk-font); text-decoration: underline; text-underline-offset: 3px; cursor: pointer; }
@media (max-width: 560px) {
  dialog { margin: auto 0 0; width: 100vw; max-width: none; max-height: 86dvh; border-radius: 16px 16px 0 0; padding-bottom: env(safe-area-inset-bottom); }
  @keyframes in { from { transform: translateY(24px); opacity: 0; } }
  input { font-size: 16px; }
  .row { min-height: 50px; }
  .tools .detail { white-space: normal; display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-height: 15px; }
  .foot { display: none; }
}`;

  let ui, home = null, homeError = null, found = null, read = null, selected = 0, moved = false, timer = 0, asking = 0, stop = null, gift = null, talk = null, last = null; // last is the talk from before the panel was closed

  function build() {
    const host = el('deck-switcher');
    const shadow = host.attachShadow({ mode: 'open' });
    const sheet = new CSSStyleSheet();
    sheet.replaceSync(CSS);
    shadow.adoptedStyleSheets = [sheet];
    const input = el('input', { type: 'search', placeholder: '跳转、搜索，或记一件事', autocomplete: 'off', spellcheck: false, enterKeyHint: 'go', 'aria-label': '跳转、搜索，或记一件事', role: 'combobox', 'aria-controls': 'list', 'aria-expanded': 'true', oninput: typed, onkeydown: key });
    const list = el('div', { className: 'list', id: 'list', role: 'listbox', 'aria-label': '结果' });
    const busy = el('span', { className: 'busy' });
    const dialog = el('dialog', { 'aria-label': '切换与搜索', onclick: (e) => { if (e.target === dialog) dialog.close(); }, onclose: () => { asking++; stop?.abort(); busy.classList.remove('on'); last = talk || last; talk = null; } },
      el('div', { className: 'top' }, drawing(PLAIN.search, 17), input, busy), list,
      el('div', { className: 'foot' }, el('span', {}, el('kbd', {}, '↑↓'), '选择'), el('span', {}, el('kbd', {}, '↵'), '打开'), el('span', {}, el('kbd', {}, mac ? '⌘↵' : 'Ctrl ↵'), '新标签页打开'), el('span', {}, el('kbd', {}, mac ? '⌘J' : 'Ctrl J'), '随处呼出')));
    shadow.append(dialog);
    document.documentElement.append(host);
    return { shadow, dialog, input, list, busy, links: [] };
  }

  // send asks where something of the page that is open should go: { title, text, url }.
  // Whatever takes it opens filled in, for a last look. kept says Deck has it already.
  function send({ title = '', text = '', url = '', kept = false }) {
    const line = title.replace(/\s+/g, ' ').trim();
    open('', { title: line || text.replace(/\s+/g, ' ').trim().slice(0, 200) || url, text: line ? text.trim() : '', url, kept, own: url.startsWith(location.origin + '/') });
  }

  function hint(text) {
    ui.input.placeholder = text;
    ui.input.setAttribute('aria-label', text);
  }

  function open(text = '', handed = null) {
    ui ||= build();
    if (ui.dialog.open) { ui.dialog.close(); return; }
    gift = handed;
    hint(gift ? '送到哪里' : home?.asks ? '跳转、搜索、提问，或记一件事' : '跳转、搜索，或记一件事');
    ui.input.value = text;
    found = read = null; selected = 0; moved = false;
    draw();
    ui.dialog.showModal();
    ui.input.focus();
    load();
    if (text) typed();
  }

  async function load(again = 3) {
    try { home = await ask('home'); homeError = null; }
    catch (e) { homeError = e; if (e.status === 401) home = null; }
    if (!ui?.dialog.open) return;
    draw();
    // A tool that has not answered yet does so in a moment.
    if (home && again && home.apps.some((a) => a.state === 'wait')) setTimeout(() => ui.dialog.open && load(again - 1), 2000);
  }

  // question has a line answered, in the place of the list. The answer comes in
  // parts; what it says to do next is done from here, one press for each.
  async function question(q) {
    if (!ui?.dialog.open) open();
    const before = [...(talk?.before || []), ...(talk?.text ? [{ q: talk.q, a: talk.text }] : [])].slice(-4);
    const mine = talk = { q, before, doing: [], steps: [] };
    clearTimeout(timer); stop?.abort(); asking++;
    ui.busy.classList.remove('on');
    ui.input.value = '';
    hint('接着问，或者找别的');
    draw();
    try {
      const { id } = await ask('ask', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ text: q, before }) });
      for (let seen = 0, missed = 0; mine === talk || mine === last;) {
        let got;
        try { got = await ask(`ask?id=${encodeURIComponent(id)}&seen=${seen}`); missed = 0; }
        catch (e) { if (e.status && e.status < 500 || ++missed > 3) throw e; await new Promise((go) => setTimeout(go, 1000)); continue; }
        seen = got.seen;
        Object.assign(mine, { doing: got.doing, text: got.text, steps: got.steps, error: got.error, over: got.done });
        if (mine === talk) draw();
        if (got.done) return;
      }
    } catch (e) {
      Object.assign(mine, { error: e.message, over: true });
      if (mine === talk) draw();
    }
  }

  // settle does a step, or takes it back.
  async function settle(s, back = false) {
    const undo = s.undo;
    Object.assign(s, { state: 'busy', problem: '' });
    draw();
    try {
      const body = back ? s.kind === 'make' ? { undo } : { app: s.app, item: s.item, action: undo } : s.kind === 'make' ? { text: s.line, make: true, title: document.title, url: location.href } : { app: s.app, item: s.item, action: s.action };
      const done = await ask(s.kind === 'make' ? 'capture' : 'act', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
      Object.assign(s, back ? { state: '', undo: '' } : { state: 'done', said: done.text, undo: done.undo });
      window.dispatchEvent(new CustomEvent('deck:captured'));
    } catch (e) { Object.assign(s, back ? { state: 'done' } : { state: '' }, { problem: e.message }); if (back) say(e.message); }
    if (ui.dialog.open) draw();
  }

  // told draws an answer: paragraphs, and lists of the lines that begin with a dash.
  function told(text) {
    const out = [];
    for (const line of text.split('\n')) {
      const point = /^\s*[-•*]\s+(.*)$/.exec(line), last = out.at(-1);
      if (!line.trim()) continue;
      if (!point) out.push(el('p', {}, line.trim()));
      else if (last?.tagName === 'UL') last.append(el('li', {}, point[1]));
      else out.push(el('ul', {}, el('li', {}, point[1])));
    }
    return out;
  }

  function answer() {
    return el('div', { className: 'said', 'aria-live': 'polite' }, el('q', {}, talk.q),
      talk.text ? told(talk.text) : null,
      talk.error ? el('p', { className: 'bad' }, talk.error) : null,
      talk.over ? null : el('div', { className: 'doing' }, el('span', { className: 'busy' }), talk.doing.at(-1) || '正在问'));
  }

  function typed() {
    selected = talk && !ui.input.value.trim() ? -1 : 0; moved = false;
    stop?.abort();
    clearTimeout(timer);
    const q = ui.input.value.trim();
    draw();
    const search = home && !gift && q.length > 1;
    ui.busy.classList.toggle('on', search);
    const mine = ++asking;
    if (!search) return;
    timer = setTimeout(async () => {
      // What the line says is known at once, what the tools have takes longer.
      ask('read?text=' + encodeURIComponent(q)).then((got) => { if (mine === asking) { read = { query: q, ...got }; if (got.kind) draw(); } }, () => {});
      // Every answer has all there is so far; those who are still at it are asked for again.
      stop = new AbortController();
      for (let seen = 0, more = true; more;) {
        try {
          const got = await ask(`find?q=${encodeURIComponent(q)}&seen=${seen}`, { signal: stop.signal });
          if (mine !== asking) return;
          more = got.waiting?.length > 0 && got.seen > seen;
          seen = got.seen;
          found = later(found, q, got);
        } catch (e) {
          if (mine !== asking) return;
          more = false;
          found = seen ? { ...found, missing: [...found.missing, ...found.waiting], waiting: [] } : { query: q, hits: [], missing: [], error: e.message };
        }
        ui.busy.classList.toggle('on', more);
        draw();
      }
    }, 220);
  }

  function draw() {
    const query = ui.input.value;
    const commands = typeof window.deckCommands === 'function' ? window.deckCommands() : [];
    const answering = talk && !query.trim();
    const groups = rows({ query, home, found, commands, here, gift, read, talk, last });
    const nodes = gift ? [el('div', { className: 'gift' }, gift.title)] : answering ? [answer()] : [];
    const at = moved && ui.links[selected]?.r.key;
    ui.links = [];
    if (!home && homeError) {
      if (homeError.status === 401) {
        groups.unshift({ title: '', rows: [{ key: 'signin', icon: 'signin', title: '登录 Deck', detail: '登录一次，所有工具都能直接进', href: root + 'signin?next=' + encodeURIComponent(location.pathname + location.search + location.hash) }] });
      } else nodes.push(el('div', { className: 'note bad' }, '连不上 Deck，暂时不能切换和搜索'));
    } else if (!home && !answering) { nodes.push(el('div', { className: 'note' }, '正在读取…')); groups.length = 0; }
    for (const g of groups) {
      if (g.title) nodes.push(el('h3', {}, g.title, g.more ? el('span', {}, g.more) : null));
      const box = el('div', { className: g.title === '工具' && !query.trim() ? 'tools' : '' });
      for (const r of g.rows) box.append(row(r));
      nodes.push(box);
    }
    if (found && found.query === query.trim()) {
      if (found.error) nodes.push(el('div', { className: 'note bad' }, found.error));
      else {
        if (found.waiting?.length) nodes.push(el('div', { className: 'note' }, `还在找 ${found.waiting.join('、')}`));
        if (found.missing.length) nodes.push(el('div', { className: 'note' }, `${found.missing.join('、')} 没有及时返回结果`));
      }
    }
    const top = ui.list.scrollTop;
    ui.list.replaceChildren(...nodes);
    ui.list.scrollTop = top;
    // What was picked stays picked, wherever it stands now.
    const still = at ? ui.links.findIndex((l) => l.r.key === at) : -1;
    // Nothing is picked below an answer until somebody does: Enter was for the question.
    select(still >= 0 ? still : answering ? -1 : Math.min(selected, ui.links.length - 1), false);
  }

  function row(r) {
    const n = ui.links.length;
    const node = el(r.href ? 'a' : 'div', { className: 'row', role: 'option', id: 'r' + n, tabIndex: -1, href: r.href, onpointermove: () => { if (n !== selected) { moved = true; select(n, false); } }, onclick: (e) => choose(r, e) },
      r.app ? icon(r.app) : el('span', { className: 'glyph' }, drawing(PLAIN[r.icon], 16)),
      el('span', { className: 'text' }, el('span', { className: 'title' }, r.title), r.detail ? el('span', { className: 'detail ' + (r.app && /^(app|step):/.test(r.key) ? r.tone || '' : '') }, r.detail) : null),
      r.side ? el('span', { className: 'side ' + (r.tone || '') }, r.side) : null,
      r.press ? el('span', { className: 'press' }, r.busy ? el('span', { className: 'busy' }) : null, r.press) : null,
      r.badge ? el('span', { className: 'badge' }, String(r.badge)) : null,
      r.here ? el('span', { className: 'side' }, '当前') : null);
    ui.links.push({ node, r });
    return node;
  }

  function select(n, scroll = true) {
    ui.links[selected]?.node.classList.remove('on');
    selected = n;
    const now = ui.links[selected]?.node;
    now?.classList.add('on');
    ui.input.setAttribute('aria-activedescendant', now ? now.id : '');
    if (scroll) now?.scrollIntoView({ block: 'nearest' });
  }

  function key(e) {
    if (e.isComposing) return;
    const n = ui.links.length;
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); moved = true; if (n) select(selected < 0 ? (e.key === 'ArrowDown' ? 0 : n - 1) : (selected + (e.key === 'ArrowDown' ? 1 : n - 1)) % n); }
    else if (e.key === 'Enter') { e.preventDefault(); const l = ui.links[selected]; if (l) choose(l.r, e, true); }
    else if (e.key === 'Escape') { e.preventDefault(); if (ui.input.value) { ui.input.value = ''; typed(); } else ui.dialog.close(); }
    e.stopPropagation();
  }

  async function choose(r, e, typed = false) {
    if (r.href) {
      const apart = e.metaKey || e.ctrlKey;
      if (apart && !typed) return; // the browser opens the link
      e.preventDefault();
      ui.dialog.close();
      if (apart) window.open(r.href, '_blank', 'noopener'); else location.assign(r.href);
      return;
    }
    if (r.ask) { question(r.ask); return; }
    if (r.again) { talk = last; hint('接着问，或者找别的'); draw(); return; }
    if (r.key.startsWith('step:')) { if (r.undo) settle(r.undo, true); else if (r.settle) settle(r.settle); return; }
    ui.dialog.close();
    if (r.run) { r.run(); return; }
    if (r.capture) {
      const done = await capture({ text: r.capture, title: document.title, url: gift?.own ? gift.url : location.href, ...(r.make && { make: true }) });
      if (done) say(done.text || '已收进 Deck 收件箱', done.undo && (async () => { const back = await capture({ undo: done.undo }); if (back) say(back.text); }));
    }
  }
  async function capture(body) {
    try { const done = await ask('capture', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }); window.dispatchEvent(new CustomEvent('deck:captured')); return done || {}; }
    catch (err) { say(err.message); return null; }
  }

  function say(text, undo) {
    ui.shadow.querySelectorAll('.toast').forEach((t) => t.remove());
    const t = el('div', { className: 'toast', role: 'status' }, text, undo ? el('button', { type: 'button', onclick: () => { t.remove(); undo(); } }, '撤销') : null);
    ui.shadow.append(t);
    setTimeout(() => t.remove(), undo ? 8000 : 2600);
  }

  addEventListener('keydown', (e) => {
    if (!(mac ? e.metaKey : e.ctrlKey) || e.altKey || e.shiftKey) return;
    const k = e.key.toLowerCase();
    if (k !== 'j' && !(k === 'k' && script.hasAttribute('data-k'))) return;
    if (!mac && e.target.closest?.('.xterm')) return; // Ctrl+J and Ctrl+K mean something in a terminal
    e.preventDefault();
    e.stopPropagation();
    open();
  }, true);
  document.addEventListener('click', (e) => {
    const t = e.target.closest?.('[data-deck]');
    if (!t || e.metaKey || e.ctrlKey) return;
    e.preventDefault();
    open();
  });

  // A phone shows the first entries of the navigation at the foot of the screen.
  // 更多 (dk-more) lists the others, which are still in the page, and presses them.
  document.addEventListener('click', (e) => {
    if (!e.target.closest?.('.dk-more')) return;
    const rest = [...document.querySelectorAll('.dk-side :is(.dk-nav-item, .dk-nav-title)')]
      .filter((n) => !n.matches('.dk-more') && !n.offsetParent && !n.closest('[hidden]'))
      .filter((n, i, all) => n.matches('.dk-nav-item') || all[i + 1]?.matches('.dk-nav-item'));
    const sheet = el('dialog', { className: 'dk-dialog small', 'aria-label': '更多', onclose: () => sheet.remove(), onclick: (ev) => { if (ev.target === sheet) sheet.close(); } }, el('div', {}, rest.map((n) => {
      const copy = n.cloneNode(true);
      copy.removeAttribute('id');
      if (n.matches('.dk-nav-item')) copy.addEventListener('click', (ev) => { ev.preventDefault(); ev.stopPropagation(); sheet.close(); n.click(); });
      return copy;
    })));
    document.body.append(sheet);
    sheet.showModal();
  });

  // Have the list at hand before it is asked for.
  const joined = 'deck-joined ' + root; // some tools share an address
  let touched = false;
  for (const kind of ['pointerdown', 'keydown', 'input', 'wheel']) addEventListener(kind, () => { touched = true; }, { capture: true, once: true, passive: true });
  setTimeout(async () => {
    if (!home && !homeError) await load(0);
    let last = NaN;
    try { last = Number(localStorage.getItem(joined) ?? NaN); } catch { return; }
    if (!joins({ error: homeError, touched, last, now: Date.now(), agent: navigator.userAgent }) || window !== top) return;
    try { localStorage.setItem(joined, Date.now()); } catch { return; }
    location.replace(root + 'signin?quiet=1&next=' + encodeURIComponent(location.pathname + location.search + location.hash));
  }, 1200);

  window.deck = { open: (text) => open(text), ask: question, asks, send, icon, when, ago, pressing };
})();
