// fitWhenShown fits a terminal to its element only while the element has a size. A terminal whose
// tab is hidden (display: none) has none, and fitting it then shrinks it to xterm's least window,
// which its resize sends to the shell: measured 2026-12-08 in Chromium 159, a hidden job terminal
// sent the shell 27 rows by 12 columns, so anything it wrote meanwhile wrapped at 12 columns.
export function fitWhenShown(element: { clientWidth: number; clientHeight: number }, fit: { fit: () => void }): boolean {
  if (element.clientWidth <= 0 || element.clientHeight <= 0) {
    return false;
  }
  fit.fit();

  return true;
}
