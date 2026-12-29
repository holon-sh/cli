import { App } from "holon-sh";

const app = new App({
  name: "{{.Name}}",
  version: "0.1.0",
  description: "The {{.App}} app",
{{- if .Page}}
  page: new URL("./dist/", import.meta.url),
{{- end}}
});
export default app;

/** Greet someone by name. */
export const greet = app.fn.read(
  ({ name }: { /** Who to greet. */ name: string }): string => `Hello, ${name}!`,
{{- if .Page}}
  { page: true },
{{- end}}
);
