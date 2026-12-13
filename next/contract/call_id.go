package contract

// ToolCallIDArgument is reserved for box-internal attribution, not model input: the model's call a Dyna tool call runs
// under.
const ToolCallIDArgument = "_dynaCallId"

// ToolInvocationArgument is reserved beside it: the harness's ID of the Dyna tool call itself, which a nested call of a
// script has of its own. A harness that runs outside the box names its call to compute with it.
const ToolInvocationArgument = "_dynaInvocationId"

// ToolCallIDEnv carries shell-call attribution to commands in the box.
const ToolCallIDEnv = "DYNA_TOOL_CALL_ID"
