# Turn schemas

`embed.go` lists the JSON schemas Agent Chat sends to providers. **Intake** and **LeadTurn** define the project plan. **WorkerReport** and **Learning** define the worker and learning replies. **LiveCorrection** classifies an in-flight correction. **Consult** defines a read-only consultation or review reply.

The checked-in JSON files are the provider transport contract. The schemas include the workspace plan, home-folder permission request, and multi-folder check target.

When you change a turn contract, update its JSON schema, Go types, prompt, and validation together. Keep local schema references inlined for provider transport. Check required fields, nullability, and `additionalProperties: false` for object schemas. The app also checks relationships between fields and plan revisions.

The app supports only `npm-ci`, `npm-install`, and `go-mod-download` as dependency preparation recipes. Worker attachments go in app-owned project data. A surviving warm worker can continue after preparation. If its ephemeral channel has closed, open a new channel.
