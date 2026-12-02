# Route replies to forwarded worker questions

A PO reviewing an authenticated private worker message can explicitly forward its question to the operator, or forward it privately to Root for a second hop. Either forwarder can keep the wording or supply a summary. The operator sees who originally asked the question and who sent the message in the current conversation.

Each forward stores one link to the immediate source. The operator's ordinary reply keeps its separate `reply_to` link to the displayed message. Agent Chat verifies the source chain, pins the authenticated answer and original question, and queues a reply action for the appointed PO. The action names the exact worker and original question. Agent Chat copies the answer unchanged into a private PO-to-worker reply, records one delivery, and queues a text response from the worker directly to the operator. A Root forward uses the same PO relay without a second Root turn.

## Scope and permissions

- Use one source per forward. For questions from different workers, create separate forwards, so the operator can reply to each individually. A PO-authored question and historical messages with no source link keep normal reply routing.
- The worker receives only the original question and the authenticated text answer. Original attachments, private chat history, and other summaries stay in their existing conversations. A reply with attachments stays in the operator conversation, with a notice explaining that the relay accepts text only.
- Forwarding and relay turns do not grant work, workspace, or approval authority. Relay work uses the normal agent queue and accounting, and dedicated native conversation turns have no shell, apps, or subagents. A stopped project or invalid or unavailable recipient leaves a visible record of the operator's answer and why it was not relayed.
- The send status reports a durable worker delivery, a pending PO relay, or an unavailable relay. It does not report that the worker has answered. The worker's response appears separately in the operator's direct conversation with that worker.

For example, a worker privately asks the PO which layout to use. The PO summarizes the question to Root, then Root forwards it to the operator. When the operator quotes Root's message to choose a layout, the PO relays the choice to the original worker. If the PO independently asks which layout to use and merely attaches worker evidence, the reply stays with the PO.
