import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

export default function (pi: ExtensionAPI) {
  pi.registerTool({
    name: "reply_in_slack_thread",
    label: "Reply in Slack",
    description: "Send a Markdown message to the Slack thread that started this conversation.",
    parameters: Type.Object({ message: Type.String({ minLength: 1 }) }),
    async execute(_toolCallId, { message }) {
      if (message.trim() === "") {
        throw new Error("Provide a nonblank Slack reply.");
      }

      return {
        content: [{ type: "text", text: "Message emitted for forwarding." }],
        details: undefined,
      };
    },
  });
}
