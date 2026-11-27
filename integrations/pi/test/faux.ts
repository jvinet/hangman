/**
 * Test-only Pi extension: a faux model that makes the bash tool calls listed
 * in HANGMAN_PI_TEST_STEPS (a JSON array of bash tool arguments), one per
 * turn, then says "done". It writes the context of its first turn, system
 * prompt included, to HANGMAN_PI_TEST_CONTEXT. No model is called.
 */
import { writeFileSync } from "node:fs";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { fauxAssistantMessage, fauxProvider, fauxToolCall } from "@earendil-works/pi-ai";

export default function (pi: ExtensionAPI) {
	const steps = JSON.parse(process.env.HANGMAN_PI_TEST_STEPS ?? "[]") as Record<string, unknown>[];
	const contextFile = process.env.HANGMAN_PI_TEST_CONTEXT;
	const faux = fauxProvider({ provider: "faux", models: [{ id: "faux-1" }] });
	faux.setResponses([
		...steps.map((args, i) => (context: unknown) => {
			if (i === 0 && contextFile) writeFileSync(contextFile, JSON.stringify(context));
			return fauxAssistantMessage(fauxToolCall("bash", args, { id: `call-${i}` }), { stopReason: "toolUse" });
		}),
		fauxAssistantMessage("done"),
	]);
	pi.registerProvider(faux.provider);
}
