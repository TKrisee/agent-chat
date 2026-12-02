# Route replies to forwarded worker questions

Agent Chat records the message an operator replied to. When a project owner (PO) or Root forwards a worker’s question, the operator-facing message currently carries the forwarder’s identity alone. The operator’s reply therefore reaches the forwarder, and the worker may never see the answer.

## Proposed behavior

- Offer an explicit **Forward worker question** action. Store a nullable source-message link on each forwarded message. Each link points to one immediate source, so a worker → PO → Root chain remains traceable when either forwarder summarizes the question. Keep `reply_to` as a separate link to the visible message the operator answered.
- Verify each link against the authenticated author, recipient, conversation, project, and permission to share the source. Follow the links to the original registered worker only when the chain is valid. Attribute the original question to that worker and each summary to its author.
- When the operator replies to a forward, prompt the receiving PO to route the exact authenticated answer. Resolve the original source sender and message ID in the app, and give the PO a supported send/reply action bound to those exact IDs and the operator answer. If Root made the final forward, deliver that same relay request to the appointed PO without a second Root turn. Record one delivery receipt, then let the originating worker answer the operator directly. Limit worker context to the exact answer and permitted question evidence, and preserve normal job and usage accounting.
- Forward one worker source per question. If a message covers several questions, send separately addressable forwards or let the operator select the exact question. PO-authored asks stay with the PO. A separate, explicit assignment can name a different owner. Text, attachment authorship, and proximity in a conversation confer no routing authority.
- Keep existing stop, privacy, workspace, and role checks. A conversational answer leaves approvals, delegations, and production authority under their existing controls. When a recipient or sharing permission is unavailable, retain the reply and show a delivery failure. An ordinary reply stays with its existing recipient when the source-message link is null, including historical messages.

## Examples

A UI worker asks the PO which settings concept to take forward. The PO summarizes the question to Root, and Root forwards it to the operator. The operator quotes Root’s message. Agent Chat follows the two source links and gives the PO an exact reply action for UI’s source message and the authenticated operator answer. The PO sends it once, and UI can respond directly to the operator.

A PO asks about both a UI direction and a missing character concept while attaching worker evidence. The two questions are PO-authored unless the PO explicitly forwards a worker’s source question. Attaching either document leaves the reply route with the PO.

## Acceptance checks

- A verbatim PO forward and a summarized PO → Root forward each deliver one authenticated answer to the same original worker. Retrying the identical reply preserves one delivery and one worker turn.
- The PO’s send/reply action commits one delivery receipt bound to the exact source and answer. The worker’s response appears in the operator’s direct conversation without another Root turn.
- A changed recipient, foreign or inaccessible source, invalid chain, or ambiguous multi-question reply gives no worker dispatch. The operator can see why delivery did not occur.
- A stopped project or unavailable worker follows existing admission rules. A forwarded reply cannot approve, reopen, or dispatch production work, or expose private messages or attachments outside the authorized chain.
- An ordinary PO-authored question and a historical message without a source link keep the existing reply behavior.
