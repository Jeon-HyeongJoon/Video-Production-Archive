// Motion shared by navigation and data arrival: a View Transition when the
// browser has one, a plain update otherwise.

const $root = document.documentElement;
const canTransition = typeof document.startViewTransition === "function";
let token = 0;

// settle lets Preact draw the update before a transition takes its picture.
export const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

// How long leaving content stays mounted while it folds or fades out.
export const EXIT_MS = 260;

export const reducedMotion = matchMedia("(prefers-reduced-motion: reduce)");

// transition runs update inside a View Transition of the given kind; CSS picks
// the movement by html[data-vt]. A hidden tab updates without one.
export async function transition(kind, update, after) {
  const run = async () => {
    update();
    await settle();
    after?.();
  };
  if (document.hidden) return run();
  if (kind === "list" && document.querySelector('a[href^="#/"]:active')) {
    // Keep the pressed link in place through pointerup and the ensuing click.
    // Reordering the rows, or taking a transition snapshot, can steal the click.
    await new Promise((resolve) => {
      const listeners = new AbortController();
      const release = () => {
        listeners.abort();
        setTimeout(resolve, 0);
      };
      for (const event of ["pointerup", "pointercancel", "keyup", "blur"]) {
        window.addEventListener(event, release, { signal: listeners.signal });
      }
    });
    return run();
  }
  if (!canTransition || (kind === "list" && $root.dataset.vt?.startsWith("nav-"))) return run();
  const mine = ++token;
  $root.dataset.vt = kind;
  const view = document.startViewTransition(run);
  view.ready.catch(() => {});
  return view.finished.catch(() => {}).finally(() => {
    if (mine === token) delete $root.dataset.vt;
  });
}
