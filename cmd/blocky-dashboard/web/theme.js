'use strict';

// Applies the colour theme and the chart colours before the page is drawn, so
// they never flash in the wrong ones. Loaded without defer from <head>; app.js
// adds the theme switch and the settings dialog.
//
// Both are kept in localStorage, which stays in this browser and is never
// sent to the server:
//   theme   "light", "dark", or absent for "system" (follow the OS setting)
//   colors  {"preset": "<id>"} or {"custom": {"series": "#rrggbb", "blocked": "#rrggbb"}};
//           absent means the default preset
(() => {
  const media = window.matchMedia('(prefers-color-scheme: dark)');

  // Colour presets for total and blocked queries. Each has a shade per theme,
  // checked for colour-blind separation and 3:1 contrast on the panels.
  const presets = [
    { id: 'cyan-rose', name: 'Cyan & Rose', light: ['#0e9fbe', '#d55181'], dark: ['#0aa5c8', '#d55181'] },
    { id: 'ocean-ember', name: 'Ocean & Ember', light: ['#2a78d6', '#eb6834'], dark: ['#3987e5', '#d95926'] },
    { id: 'cyan-ember', name: 'Cyan & Ember', light: ['#0e9fbe', '#eb6834'], dark: ['#0aa5c8', '#d95926'] },
    { id: 'cyan-amber', name: 'Cyan & Amber', light: ['#0e9fbe', '#c98500'], dark: ['#0aa5c8', '#c98500'] },
    { id: 'iris-rose', name: 'Iris & Rose', light: ['#6250d6', '#d55181'], dark: ['#9085e9', '#d55181'] },
    { id: 'jade-ember', name: 'Jade & Ember', light: ['#199e70', '#eb6834'], dark: ['#199e70', '#d95926'] },
    { id: 'classic', name: 'Grey & Red', light: ['#a1a1aa', '#ef4444'], dark: ['#71717a', '#ef4444'] },
  ];
  const defaultPreset = 'cyan-rose';
  const hex = /^#[0-9a-f]{6}$/i;

  function read(key) {
    try {
      return localStorage.getItem(key);
    } catch {
      return null;
    }
  }

  function write(key, value) {
    try {
      if (value == null) localStorage.removeItem(key);
      else localStorage.setItem(key, value);
    } catch {}
  }

  function pref() {
    const v = read('theme');
    return v === 'light' || v === 'dark' ? v : 'system';
  }

  // colors returns the saved choice, falling back to the default for anything
  // missing or malformed.
  function colors() {
    try {
      const c = JSON.parse(read('colors') || 'null');
      if (c && c.custom && hex.test(c.custom.series) && hex.test(c.custom.blocked)) {
        return { custom: { series: c.custom.series.toLowerCase(), blocked: c.custom.blocked.toLowerCase() } };
      }
      if (c && presets.some(p => p.id === c.preset)) return { preset: c.preset };
    } catch {}
    return { preset: defaultPreset };
  }

  // resolve gives the [total, blocked] colours for a choice in a theme.
  function resolve(choice, mode) {
    if (choice.custom) return [choice.custom.series, choice.custom.blocked];
    const p = presets.find(x => x.id === choice.preset) || presets[0];
    return p[mode];
  }

  function rgba(h, alpha) {
    const n = parseInt(h.slice(1), 16);
    return `rgba(${n >> 16}, ${(n >> 8) & 255}, ${n & 255}, ${alpha})`;
  }

  function applyColors(choice) {
    const root = document.documentElement;
    if (!choice.custom && choice.preset === defaultPreset) {
      // The stylesheet's own values: nothing to override.
      ['--series', '--series-soft', '--blocked', '--blocked-soft'].forEach(k => root.style.removeProperty(k));
      return;
    }
    const mode = root.dataset.theme === 'dark' ? 'dark' : 'light';
    const [series, blocked] = resolve(choice, mode);
    const alpha = mode === 'dark' ? 0.22 : 0.15;
    root.style.setProperty('--series', series);
    root.style.setProperty('--series-soft', rgba(series, alpha));
    root.style.setProperty('--blocked', blocked);
    root.style.setProperty('--blocked-soft', rgba(blocked, alpha));
  }

  function apply() {
    const p = pref();
    document.documentElement.dataset.theme = p === 'system' ? (media.matches ? 'dark' : 'light') : p;
    applyColors(colors());
    // Lets open UI (the settings dialog) follow, e.g. when the OS switches.
    window.dispatchEvent(new Event('blockythemechange'));
  }

  function set(p) {
    write('theme', p === 'system' ? null : p);
    apply();
  }

  // setColors saves a choice; preview applies one without saving.
  function setColors(choice) {
    write('colors', !choice || (!choice.custom && choice.preset === defaultPreset) ? null : JSON.stringify(choice));
    apply();
  }

  media.addEventListener('change', apply);
  apply();
  window.blockyTheme = { pref, set, colors, setColors, preview: applyColors, resolve, presets, defaultPreset };
})();
