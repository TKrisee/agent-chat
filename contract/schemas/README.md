# Turn schemas

`embed.go` lists the JSON schemas Slop Machine sends to providers. **Intake** says where a Shop message goes. **LeadTurn** is every Lead answer: the start card, plans, reviews and replies. **WorkerReport** is what a worker hands in. **OperatorChanges** is the Lead's judgment of the operator's uncommitted files before a milestone. **Answer** is one reply to a command such as `/status` or `/learn`. **Tester** ends a try of an imported project; its findings come one by one through the app's `note_finding` tool. **Reviewer** is what the Reviewer writes to a worker after trying its part, or nothing.

When you change a turn contract, change its schema, Go type and prompt together, and keep only fields the Go code reads. Keep schema references inlined, every property required (nullable when optional) and `additionalProperties: false` on objects. The app validates the relationships between fields itself and names the problem when it rejects a result.
