# Saved connections and credentials

Save an OpenAI-compatible connection once inside theEngine. Any session for the same OS user can select its models without entering the key again. The [setup guide](../README.md#saved-connections) covers day-to-day use.

## Interaction

Open **/model → Add connection**. Choose a preset or supply the base URL, then enter a key in a dedicated masked field. Leave it blank for a keyless local server. Choose a discovered model or enter an ID manually. Search cached models immediately on later visits.

**Multiple accounts.** The implementation supports a named second account at the same URL. Each account has its own credentials and model list. Use **Manage connections** to refresh models, enter a model ID, replace the key or remove an inactive connection.

**Default and resume.** Switching affects the current chat. Choose **Set current model as default** to change the starting point for new sessions. Existing conversations restore their saved model and connection.

## Storage and session binding

1. The [catalog](../internal/providers/catalog.go) keeps URLs, model lists, opaque key references and the default in `$THEENGINE_HOME/models.json`. Revision checks and a writer lock protect concurrent changes. Keys go to the OS credential store. On macOS the system security tool accesses Keychain, so this does not guarantee isolation from other processes running as the same user.
2. The [picker](../internal/app/model_picker.go) uses the [masked setup field](../internal/tui/field.go) outside the chat editor. Discovery sends a model-list request without project content. An authentication rejection leaves saved credentials unchanged. Missing discovery allows explicit unverified setup.
3. [Session selection](../internal/app/models.go) binds a chat to its connection and model ID and prompts before sending existing history to another connection. Wait for running agents to finish before switching connections. Each connection has a separate task board and message history. Resume a child on its original connection. Scripts fail if the saved connection cannot be resolved.
4. [Configuration](../internal/config/config.go) preserves the configured endpoint and explicit overrides. The picker can switch back to the configured endpoint. Chats using configuration record an endpoint fingerprint. A missing or changed fingerprint requires confirmation in the TUI before the chat can resume.

## Verifying changes

- Exercise connection creation, credential rotation, removal and stale writes with a mock keyring. Verify that keys never enter chat input or saved history.
- Use local HTTP fixtures for discovery, authentication errors, manual entry, two accounts sharing one model ID, switching, rollback and resume.
- Exercise the built CLI in a terminal with a temporary user directory. Confirm that the default survives a restart.
- Run the race suite, vet and builds with CGO disabled. Live provider access and real Keychain permissions need separate checks with a configured account.
