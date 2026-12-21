// Injected into web scenes. Defines window.__studio with find() and outline().
(() => {
  if (window.__studio) return;
  // Keep everything in the recorded tab.
  window.open = (u) => { if (u) location.href = u; return window; };
  document.addEventListener('click', (e) => {
    const a = e.target.closest && e.target.closest('a[target], form[target]');
    if (a) a.target = '_self';
  }, true);

  const CONTROLS = 'a,button,input,select,textarea,label,summary,[role=button],[role=link],[role=tab],[role=menuitem],[role=option],[role=checkbox],[role=switch],[role=combobox],[contenteditable=true],[onclick]';
  const norm = (s) => (s || '').replace(/\s+/g, ' ').trim();
  const low = (s) => norm(s).toLowerCase();
  const visible = (e) => {
    const r = e.getBoundingClientRect(), s = getComputedStyle(e);
    return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none' && +s.opacity > 0.05;
  };
  // Typed values are left out: they could be secrets.
  const name = (e) => {
    const button = e.tagName === 'INPUT' && /^(button|submit|reset)$/.test(e.type);
    return norm(e.getAttribute('aria-label') || (button ? e.value : '') || e.textContent || e.placeholder || e.title || e.getAttribute('alt'));
  };
  const deepest = (l) => l.filter((e) => !l.some((o) => o !== e && e.contains(o)));

  function query(target) {
    if (!target.startsWith('text=')) return [...document.querySelectorAll(target)].filter(visible);
    const want = low(target.slice(5));
    const controls = [...document.querySelectorAll(CONTROLS)].filter(visible);
    const all = () => [...document.querySelectorAll('body *:not(script):not(style)')].filter((e) => low(e.textContent).includes(want) && visible(e));
    for (const pick of [
      () => controls.filter((e) => low(name(e)) === want),
      () => deepest(all().filter((e) => low(e.textContent) === want)),
      () => deepest(controls.filter((e) => low(name(e)).includes(want))),
      () => deepest(all()),
    ]) {
      const found = pick();
      if (found.length) return found;
    }
    return [];
  }

  const describe = (e) => e.tagName.toLowerCase() + (e.id ? '#' + e.id : '') + (norm(e.className && e.className.baseVal === undefined ? e.className : '') ? '.' + norm(e.className).split(' ')[0] : '');

  window.__studio = {
    find(target, instant) {
      let e;
      try { e = query(target)[0]; } catch (err) { return { error: 'not a valid CSS selector' }; }
      if (!e) return { missing: true };
      let r = e.getBoundingClientRect();
      if (r.top < 0 || r.bottom > innerHeight || r.left < 0 || r.right > innerWidth) {
        const tooTall = r.height > innerHeight;
        if (!tooTall || r.bottom < 80 || r.top > innerHeight - 80) {
          if (!e.__scrolled || Date.now() - e.__scrolled > 1500) {
            e.__scrolled = Date.now();
            e.scrollIntoView({ block: tooTall ? 'start' : 'center', inline: 'nearest', behavior: instant ? 'instant' : 'smooth' });
          }
          r = e.getBoundingClientRect();
        }
      }
      const l = Math.max(r.left, 0), t = Math.max(r.top, 0), R = Math.min(r.right, innerWidth), b = Math.min(r.bottom, innerHeight);
      if (R <= l || b <= t) return { offscreen: true };
      const x = (l + R) / 2, y = (t + b) / 2, hit = document.elementFromPoint(x, y);
      const ok = !hit || e.contains(hit) || hit.contains(e) || (hit.closest('label') && hit.closest('label').control === e);
      return { x: x * devicePixelRatio, y: y * devicePixelRatio, big: (R - l) * (b - t) > innerWidth * innerHeight / 4, covered: ok ? '' : describe(hit) };
    },
    outline() {
      const unique = (s) => { try { return document.querySelectorAll(s).length === 1; } catch (e) { return false; } };
      const selector = (e) => {
        const tag = e.tagName.toLowerCase();
        for (const a of ['data-testid', 'data-test', 'name', 'aria-label', 'placeholder']) {
          const v = e.getAttribute(a);
          if (v && unique(`${tag}[${a}=${JSON.stringify(v)}]`)) return `${tag}[${a}=${JSON.stringify(v)}]`;
        }
        if (e.id && !/\d{3,}|:/.test(e.id) && unique('#' + CSS.escape(e.id))) return '#' + CSS.escape(e.id);
        const n = name(e);
        return n && n.length <= 60 ? 'text=' + n : '';
      };
      const seen = new Set(), controls = [];
      for (const e of document.querySelectorAll(CONTROLS)) {
        if (controls.length >= 150) break;
        if (!visible(e)) continue;
        const target = selector(e);
        if (!target || seen.has(target)) continue;
        seen.add(target);
        const r = e.getBoundingClientRect();
        controls.push({ target, kind: e.getAttribute('role') || e.type || e.tagName.toLowerCase(), label: name(e).slice(0, 80), on_screen: r.bottom > 0 && r.top < innerHeight });
      }
      return {
        url: location.href, title: document.title,
        headings: [...document.querySelectorAll('h1,h2,h3')].filter(visible).slice(0, 30).map((h) => norm(h.textContent).slice(0, 120)),
        text: norm(document.body && document.body.innerText).slice(0, 3000), controls,
      };
    },
  };
})();
