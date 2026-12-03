(() => {
  const ua = navigator.userAgent || "";
  const platform = navigator.userAgentData?.platform || navigator.platform || "";
  if (/Windows/i.test(ua) || /^Win/i.test(platform)) {
    document.documentElement.dataset.platform = "windows";
  }

  const root = document.documentElement;
  const prefersDark = window.matchMedia?.("(prefers-color-scheme: dark)").matches;
  let mode = "system";
  try {
    const stored = window.localStorage.getItem("dual-dns-theme-mode");
    const legacy = window.localStorage.getItem("dual-dns-theme");
    if (stored === "system" || stored === "light" || stored === "dark") {
      mode = stored;
    } else if (legacy === "light" || legacy === "dark") {
      mode = legacy;
      window.localStorage.setItem("dual-dns-theme-mode", legacy);
    }
  } catch {
    // Storage can be unavailable before the document is ready; fall back to system.
  }
  const theme = mode === "system" ? (prefersDark ? "dark" : "light") : mode;
  root.dataset.theme = theme;
  root.dataset.themeMode = mode;
  root.dataset.themeSource = mode === "system" ? "system" : "manual";
  const colorScheme = document.querySelector('meta[name="color-scheme"]');
  if (colorScheme) colorScheme.content = theme === "dark" ? "dark" : "light";
})();
