import { createApp, h } from "vue";
import { createInertiaApp } from "@inertiajs/vue3";

const pages = import.meta.glob("./Pages/**/*.vue", { eager: true });

function ensurePageScript(id = "app") {
  if (typeof document === "undefined") return;
  const existing = document.querySelector(`script[data-page="${id}"][type="application/json"]`);
  if (existing?.textContent?.trim()) return;
  const root = document.getElementById(id);
  const raw = root?.getAttribute("data-page");
  if (!raw?.trim()) return;
  const script = document.createElement("script");
  script.type = "application/json";
  script.setAttribute("data-page", id);
  script.textContent = raw;
  document.head.appendChild(script);
}

ensurePageScript("app");

createInertiaApp({
  resolve: (name) => {
    const mod = pages[`./Pages/${name}.vue`];
    if (!mod) throw new Error(`Unknown Inertia page: ${name}`);
    return mod.default || mod;
  },
  setup({ el, App, props, plugin }) {
    if (typeof document !== "undefined") {
      document.body.classList.add("pf-body");
    }
    createApp({ render: () => h(App, props) })
      .use(plugin)
      .mount(el);
  },
});
