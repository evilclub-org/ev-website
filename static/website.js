// website: live peeks for sites that allow being framed, scaled to fit. Site text is never put
// in with innerHTML: the server renders it escaped, and this file only makes elements.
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
    f.setAttribute('title', 'live: ' + (box.dataset.title || 'site'));
    f.width = String(W);
    f.height = '800';
    f.src = src;
    const stop = document.createElement('button');
    stop.type = 'button';
    stop.className = 'k-btn peek-stop';
    stop.textContent = 'stop';
    stop.addEventListener('click', () => { f.remove(); stop.remove(); box.classList.remove('is-running'); });
    box.append(f, stop);
    box.classList.add('is-running');
    fit(box);
  }

  document.querySelectorAll('.peek').forEach((box) => {
    const btn = box.querySelector('.peek-go');
    if (!btn) return;
    fit(box);
    if (ro) ro.observe(box);
    btn.addEventListener('click', () => peek(box));
  });
})();
