import { createApp, h } from "vue";
import { createInertiaApp } from "@inertiajs/vue3";
import AppPage from "./App.vue";

document.body.classList.add("pf-body");

const pages = {
  Console: AppPage,
};

createInertiaApp({
  resolve: (name) => pages[name] || AppPage,
  setup({ el, App, props, plugin }) {
    createApp({ render: () => h(App, props) })
      .use(plugin)
      .mount(el);
  },
});
