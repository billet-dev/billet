// The person's chosen appearance, applied before the app's first paint so a dark choice never
// flashes light: a file of the app's own, since the app's policy runs no inline script. The app
// writes the same key (app/src/ui/theme.ts); anything but "light" or "dark" is the system's.
(function () {
  try {
    var chosen = window.localStorage.getItem("billet.appearance");
    if (chosen === "light" || chosen === "dark") {
      document.documentElement.setAttribute("data-theme", chosen);
    }
  } catch (e) {
    // No storage: the system's appearance.
  }
})();
