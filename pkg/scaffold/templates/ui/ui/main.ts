import { connect } from "#holon-ui";

const form = document.querySelector<HTMLFormElement>("#greet")!;
const name = document.querySelector<HTMLInputElement>("#name")!;
const greeting = document.querySelector<HTMLOutputElement>("#greeting")!;

const { app, opened } = await connect();

form.addEventListener("submit", async (event) => {
  event.preventDefault();
  greeting.value = await app.greet({ name: name.value });
});

const call = await opened;
if (call?.tool === "greet") greeting.value = call.output;
