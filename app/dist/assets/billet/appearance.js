// The person's chosen appearance, applied before the app's first paint so a light choice never
// flashes dark: a file of the app's own, since the app's policy runs no inline script. The app
// writes the same key (app/src/ui/theme.ts); with no choice, or one it does not know, the app is
// dark, its default.
(function () {
  try {
    var chosen = window.localStorage.getItem("billet.appearance");
    if (chosen === "light" || chosen === "system") {
      document.documentElement.setAttribute("data-theme", chosen);
    }
  } catch (e) {
    // No storage: dark, the default.
  }
})();
