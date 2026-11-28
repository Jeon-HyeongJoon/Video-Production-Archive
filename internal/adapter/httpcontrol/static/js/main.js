import { html, render } from "./lib.js";
import { startPolling } from "./store.js";
import { setScroller } from "./router.js";
import { App } from "./shell.js";

startPolling();
const $app = document.getElementById("app");
$app.replaceChildren();
render(html`<${App} onView=${setScroller} />`, $app);
