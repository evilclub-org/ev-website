// website: click-to-peek previews, scaled to fit. Site text is never put in with innerHTML:
// the server renders it escaped, and this file only makes elements and sets attributes.
(() => {
  'use strict';
  const W = 1280;
  const fit = (box) => box.style.setProperty('--s', String(box.clientWidth / W));
  const ro = 'ResizeObserver' in window ? new ResizeObserver((es) => es.forEach((e) => fit(e.target))) : null;

  function peek(box) {
    const src = box.dataset.src || '';
    if (!/^https:\/\/[^\s"'<>]+$/.test(src)) return; // only plain https links ever become a frame
    const f = document.createElement('iframe');
    f.setAttribute('sandbox', 'allow-scripts'); // no same-origin, no top navigation, no forms
    f.setAttribute('referrerpolicy', 'no-referrer');
    f.setAttribute('allow', '');
    f.setAttribute('loading', 'lazy');
    f.setAttribute('title', 'preview: ' + (box.dataset.title || 'site'));
    f.width = String(W);
    f.height = '800';
    f.src = src;
    const stop = document.createElement('button');
    stop.type = 'button';
    stop.className = 'k-btn peek-stop';
    stop.textContent = 'stop';
    // A site that refuses to be framed shows nothing, and the page can't tell: say so.
    const hint = document.createElement('a');
    hint.className = 'peek-hint';
    hint.href = src;
    hint.target = '_blank';
    hint.rel = 'noopener';
    hint.textContent = 'blank? it doesn\'t allow previews: open it ↗';
    stop.addEventListener('click', () => { f.remove(); stop.remove(); hint.remove(); box.classList.remove('is-running'); });
    box.append(f, stop, hint);
    box.classList.add('is-running');
    fit(box);
  }

  document.querySelectorAll('.peek').forEach((box) => {
    fit(box);
    if (ro) ro.observe(box);
    const btn = box.querySelector('.peek-go');
    if (btn) btn.addEventListener('click', () => peek(box));
  });
})();
