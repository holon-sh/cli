import { App } from "holon-sh/app";

const app = new App({
  name: "{{.Name}}",
  version: "0.1.0",
  description: "The {{.App}} app",
  page: new URL("./dist/", import.meta.url),
});
export default app;

/** Greet someone by name. */
export const greet = app.fn.read(
  ({ name }: { /** Who to greet. */ name: string }): { result: string } => ({ result: `Hello, ${name}!` }),
  { page: true },
);
