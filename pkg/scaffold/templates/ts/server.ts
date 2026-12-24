import { App, fn } from "holon-sh/app";

/** Greet someone by name. */
function greet({ name }: { /** Who to greet. */ name: string }): { result: string } {
  return { result: `Hello, ${name}!` };
}

export default new App({
  page: new URL("./dist/", import.meta.url),
  functions: {
    greet: fn.read(greet, { page: true }),
  },
});
