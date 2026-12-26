// A function on the js tier answering the greeting its build baked in: the build
// writes greeting.js from the value its environment gives it.
import { greeting } from "./greeting.js";

export default {
  async fetch() {
    return new Response(greeting);
  },
};
