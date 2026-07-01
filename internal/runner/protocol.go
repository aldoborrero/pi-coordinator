package runner

// pi RPC protocol constants. These define the wire format shared by all
// runner backends (local, docker, kubernetes) when communicating with the
// pi agent process via its stdin/stdout RPC interface.
const (
	// Message types for RPC payloads sent to pi.
	rpcPrompt   = "prompt"
	rpcSteer    = "steer"
	rpcSetModel = "set_model"

	// Model query request/response fields.
	rpcModelsQueryID      = "models_1"
	rpcGetAvailableModels = "get_available_models"
	rpcResponse           = "response"

	// Event types emitted by pi's output stream.
	rpcEventAgentEnd = "agent_end"
	rpcEventDone     = "done"
)
