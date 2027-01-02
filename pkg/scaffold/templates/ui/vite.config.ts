import { defineConfig } from "vite";
import { holon } from "{{.UI}}/vite";

export default defineConfig({ plugins: [holon()] });
