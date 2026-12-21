(() => {
  const root = document.documentElement;
  const notify = (visual, value) => {
    if (parent !== window) parent.postMessage({visual, value}, '*');
  };
  const apply = ({mode, tokens}) => {
    root.dataset.theme = root.style.colorScheme = mode;
    for (const [name, value] of Object.entries(tokens)) root.style.setProperty(name, value);
  };
  // Preview runs without a parent. The app supplies the exact active palette in
  // the fragment so even scripts in the author's head see it synchronously.
  const fragment = location.hash.slice(1);
  const light = fragment === 'light';
  const defaults = {
    '--bg': light ? '#fafafb' : '#131416', '--fg': light ? '#24262b' : '#e8e9eb',
    '--surface': light ? '#f1f2f4' : '#0c0d0e', '--raised': light ? '#fff' : '#1b1c1f',
    '--muted': light ? '#5f636c' : '#9c9fa6', '--border': light ? '#14182224' : '#ffffff24',
    '--accent': light ? '#3d5bd0' : '#93a6f5', '--success': light ? '#2f7d4a' : '#86c79b',
    '--warning': light ? '#a45500' : '#efb66d', '--danger': light ? '#b3332e' : '#ec8480',
    '--font-sans': 'system-ui, sans-serif', '--font-mono': 'ui-monospace, monospace', '--radius': '8px',
    '--chart-1': 'var(--accent)', '--chart-2': 'var(--success)', '--chart-3': 'var(--warning)',
    '--chart-4': light ? '#8a3fae' : '#d3a6ef', '--chart-5': light ? '#1f7a8c' : '#8cc8e3', '--chart-6': 'var(--danger)',
  };
  const initial = fragment.startsWith('%7B') ? JSON.parse(decodeURIComponent(fragment)) : {mode: light ? 'light' : 'dark', tokens: defaults};
  apply(initial);
  // Font declarations do not cross the frame boundary; reuse the app's cached assets.
  initial.faces?.forEach((url, index) => {
    const name = index === 4 ? 'JetBrains Mono' : 'IBM Plex Sans';
    const weight = [400, 500, 600, 700, 400][index];
    document.fonts.add(new FontFace(name, `url(${url})`, {weight: String(weight)}));
  });
  const style = document.createElement('style');
  style.textContent = `:where(html,body){margin:0;background:transparent;color:var(--fg);font:15px/1.45 var(--font-sans)}
    :where(body){display:flow-root;box-sizing:border-box;padding:4px}:where(code,pre){font-family:var(--font-mono)}`;
  document.head.append(style);
  addEventListener('message', event => {
    if (event.source === parent && event.data?.visual === 'theme') apply(event.data.value);
  });
  // Pointer events in an out-of-process frame need not hover its parent.
  // Chromium can leave a sandboxed frame hovered when the pointer moves to
  // another process. Re-arm on the parent's leave signal as well as ours.
  const enter = () => notify('hover', true);
  const arm = () => addEventListener('pointermove', enter, {once: true});
  arm();
  addEventListener('message', event => {
    if (event.source === parent && event.data?.visual === 'leave') arm();
  });
  root.addEventListener('pointerleave', () => { notify('hover', false); arm(); });
  addEventListener('keydown', event => {
    if (event.defaultPrevented || !(event.key === 'Escape' || ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k'))) return;
    event.preventDefault();
    notify('key', event.key);
  });
  let height = 0;
  window.dyna = {
    get contentHeight() { return height; },
    send(text) {
      if (navigator.userActivation.isActive && typeof text === 'string' && text.trim()) notify('send', text);
    },
  };
  addEventListener('DOMContentLoaded', () => {
    let queued = false, lastViewport = 0;
    const measure = (force = false) => {
      queued = false;
      const body = document.body;
      if (!body) return;
      const next = Math.ceil(Math.max(body.getBoundingClientRect().bottom + scrollY, body.scrollHeight));
      // A vh-sized child plus padding grows by the same amount as its viewport.
      // Stop feeding that delta back to the parent. Content changes at a fixed
      // viewport and width-driven reflows still get measured normally.
      if (!force && lastViewport && innerHeight !== lastViewport && next - height === innerHeight - lastViewport) return;
      lastViewport = innerHeight;
      if (force || height !== next || !height) notify('height', height = next);
    };
    const schedule = () => { if (!queued) { queued = true; requestAnimationFrame(() => measure()); } };
    addEventListener('message', event => {
      if (event.source === parent && event.data?.visual === 'measure') measure(true);
    });
    new ResizeObserver(schedule).observe(document.body);
    new MutationObserver(schedule).observe(root, {subtree:true, childList:true, attributes:true, characterData:true});
    addEventListener('resize', schedule);
    measure();
  });
})();
