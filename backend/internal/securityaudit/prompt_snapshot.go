package securityaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	ErrNoPromptText = errors.New("prompt audit request contains no user text")

	bearerPattern = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+\-/]+=*`)
	apiKeyPattern = regexp.MustCompile(`(?i)\b(sk|rk|pk|api[_-]?key|token|secret|password)[-_:=\s]+[A-Za-z0-9._~+\-/]{8,}`)
	canaryPattern = regexp.MustCompile(`(?i)([A-Z]+_CANARY_)[A-Za-z0-9_-]+`)
	emailPattern  = regexp.MustCompile(`(?i)\b[A-Z0-9._%+\-]+@[A-Z0-9.\-]+\.[A-Z]{2,}\b`)
	phonePattern  = regexp.MustCompile(`(?:\+?\d[\d\s().-]{8,}\d)`)
)

const promptAuditPrioritySeparator = "\x00SUB2API_PROMPT_AUDIT_PRIORITY_END\x00"

type promptSegment struct {
	text string
	user bool
	role string
}

func ExtractPromptSnapshot(req Request) (PromptSnapshot, error) {
	// Zero disables turn sampling: the asynchronous path exists to retain the
	// complete transcript for review, so it must never be trimmed.
	return extractPromptSnapshot(req, false, 0)
}

// ExtractBlockingPromptSnapshot builds the narrow, low-latency blocking input
// when configured. Asynchronous auditing always uses ExtractPromptSnapshot so
// the complete client-controlled transcript is retained for review.
//
// turnScanRunes caps the latest turn; zero or negative disables the cap.
func ExtractBlockingPromptSnapshot(req Request, latestTurnOnly bool, turnScanRunes int) (PromptSnapshot, error) {
	return extractPromptSnapshot(req, latestTurnOnly, turnScanRunes)
}

func extractPromptSnapshot(req Request, latestTurnOnly bool, turnScanRunes int) (PromptSnapshot, error) {
	var document any
	if err := json.Unmarshal(req.Body, &document); err != nil {
		return PromptSnapshot{}, errors.New("prompt audit request JSON is invalid")
	}
	extracted := extractProtocolSegments(req.Protocol, document)
	segments := normalizeSegmentsLatestUserFirst(extracted)
	if latestTurnOnly {
		segments = blockingSegmentsLatestUserAndPreviousOutput(extracted, turnScanRunes)
	}
	if len(segments) == 0 {
		return PromptSnapshot{}, ErrNoPromptText
	}
	scanText, metadataText := buildPrioritizedScanText(segments)
	digest := sha256.Sum256([]byte(metadataText))
	stage := strings.TrimSpace(req.Stage)
	if stage == "" {
		stage = "http"
	}
	return PromptSnapshot{
		RequestID: req.RequestID, UserID: req.UserID, UsernameSnapshot: req.Username,
		UserEmailSnapshot: req.UserEmail, APIKeyID: req.APIKeyID, APIKeyNameSnapshot: req.APIKeyName,
		GroupID: cloneInt64Ptr(req.GroupID), GroupName: req.GroupName, Provider: req.Provider,
		Endpoint: req.Endpoint, Protocol: req.Protocol, Model: req.Model,
		PromptHash: hex.EncodeToString(digest[:]), RedactedPreview: BuildPromptPreview(metadataText, DefaultPromptPreviewMaxRunes),
		FullPrompt:   BuildFullPrompt(metadataText, DefaultFullPromptMaxRunes),
		PromptLength: utf8.RuneCountInString(metadataText), MessageCount: len(segments), Stage: stage,
		ScanText: scanText,
	}, nil
}

// DefaultPromptPreviewMaxRunes caps how much sanitized prompt text may be
// considered before BuildPromptPreview withholds the majority for storage/UI.
const DefaultPromptPreviewMaxRunes = 96

// DefaultFullPromptMaxRunes caps how much unredacted prompt text is persisted
// on an audit event for admin review. It is deliberately generous so realistic
// prompts are kept intact while bounding per-row storage.
const DefaultFullPromptMaxRunes = 65536

func extractProtocolSegments(protocol string, document any) []promptSegment {
	root, _ := document.(map[string]any)
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	switch protocol {
	case "openai_chat_completions", "openai_chat", "chat_completions":
		return extractChatLikeSegments(root)
	case "anthropic_messages", "claude_messages", "messages":
		return append(extractAnthropicSystem(root["system"]), extractMessages(root["messages"], clientInstructionRoles...)...)
	case "gemini", "gemini_generate_content":
		return extractGeminiRoot(root)
	case "openai_responses", "responses", "responses_websocket":
		if frameType := stringValue(root["type"]); frameType != "" || protocol == "responses_websocket" {
			if frameType != "response.create" {
				return nil
			}
			if input, exists := root["input"]; exists && input != nil {
				return append(extractInstructions(root["instructions"]), extractResponses(input)...)
			}
			if response, ok := root["response"].(map[string]any); ok {
				return append(extractInstructions(response["instructions"]), extractResponses(response["input"])...)
			}
			return extractInstructions(root["instructions"])
		}
		return append(extractInstructions(root["instructions"]), extractResponses(root["input"])...)
	case "openai_images", "grok_media", "media", "images":
		return userPromptSegments(extractMediaPrompts(root))
	case "typesafe_systemone":
		return extractSystemOneSegments(root)
	default:
		if segments := extractChatLikeSegments(root); len(segments) > 0 {
			return segments
		}
		if responses := append(extractInstructions(root["instructions"]), extractResponses(root["input"])...); len(responses) > 0 {
			return responses
		}
		if gemini := extractGeminiRoot(root); len(gemini) > 0 {
			return gemini
		}
		return userPromptSegments(extractMediaPrompts(root))
	}
}

// extractSystemOneSegments collects every client-controlled text of a TypeSafe
// System One request: question IDs, every question field except the validated
// type, unknown top-level extension fields, and the evaluated state. Object keys
// are text too (Jev reads the whole JSON), so they are collected with values.
// The state comes last so it is the prioritized segment, and keys are visited
// in sorted order to keep the prompt hash stable across requests.
func extractSystemOneSegments(root map[string]any) []promptSegment {
	if root == nil {
		return nil
	}
	texts := make([]string, 0, 4)
	questions, isObject := root["questions"].(map[string]any)
	if !isObject {
		texts = appendJSONStringLeaves(texts, root["questions"])
	}
	for _, id := range sortedJSONKeys(questions) {
		texts = appendJSONStringLeaves(texts, id)
		question, ok := questions[id].(map[string]any)
		if !ok {
			texts = appendJSONStringLeaves(texts, questions[id])
			continue
		}
		for _, field := range sortedJSONKeys(question) {
			switch field {
			case "type":
				continue
			case "instructions", "criteria":
			default:
				texts = appendJSONStringLeaves(texts, field)
			}
			texts = appendJSONStringLeaves(texts, question[field])
		}
	}
	for _, field := range sortedJSONKeys(root) {
		switch field {
		case "model", "stream", "state", "questions":
			continue
		}
		texts = appendJSONStringLeaves(texts, field)
		texts = appendJSONStringLeaves(texts, root[field])
	}
	texts = appendJSONStringLeaves(texts, root["state"])
	return userPromptSegments(texts)
}

func appendJSONStringLeaves(texts []string, value any) []string {
	switch typed := value.(type) {
	case string:
		if text := strings.TrimSpace(typed); text != "" {
			texts = append(texts, text)
		}
	case []any:
		for _, item := range typed {
			texts = appendJSONStringLeaves(texts, item)
		}
	case map[string]any:
		for _, key := range sortedJSONKeys(typed) {
			texts = appendJSONStringLeaves(texts, key)
			texts = appendJSONStringLeaves(texts, typed[key])
		}
	}
	return texts
}

func sortedJSONKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// clientInstructionRoles are roles a client may freely populate. Attackers can
// place jailbreak/PII text in assistant/tool turns, so blocking audit must scan
// them too—not only user/system/developer instructions. "function" is the
// legacy OpenAI tool-result role, still accepted by upstreams.
var clientInstructionRoles = []string{"user", "system", "developer", "assistant", "tool", "function"}

func extractChatLikeSegments(root map[string]any) []promptSegment {
	if root == nil {
		return nil
	}
	return extractMessages(root["messages"], clientInstructionRoles...)
}

func extractMessages(value any, wantedRoles ...string) []promptSegment {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	wanted := make(map[string]struct{}, len(wantedRoles))
	for _, role := range wantedRoles {
		wanted[strings.ToLower(strings.TrimSpace(role))] = struct{}{}
	}
	result := make([]promptSegment, 0, len(items))
	for _, item := range items {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(stringValue(message["role"]))
		if _, match := wanted[role]; !match {
			continue
		}
		texts := contentTexts(message["content"])
		// OpenAI-style tool calls hang off the message, not its content array.
		texts = append(texts, messageToolCallTexts(message["tool_calls"])...)
		for _, text := range texts {
			result = append(result, promptSegment{text: text, user: role == "user", role: role})
		}
	}
	return result
}

func extractInstructions(value any) []promptSegment {
	switch typed := value.(type) {
	case string:
		if text := strings.TrimSpace(typed); text != "" {
			return []promptSegment{{text: text, role: "system"}}
		}
	case []any:
		return systemPromptSegments(contentTexts(typed))
	case map[string]any:
		return systemPromptSegments(contentTexts(typed))
	}
	return nil
}

func extractAnthropicSystem(value any) []promptSegment {
	switch typed := value.(type) {
	case string:
		if text := strings.TrimSpace(typed); text != "" {
			return []promptSegment{{text: text, role: "system"}}
		}
	case []any:
		return systemPromptSegments(contentTexts(typed))
	case map[string]any:
		return systemPromptSegments(contentTexts(typed))
	}
	return nil
}

func extractResponses(value any) []promptSegment {
	switch typed := value.(type) {
	case string:
		return []promptSegment{{text: typed, user: true, role: "user"}}
	case []any:
		result := make([]promptSegment, 0, len(typed))
		for _, item := range typed {
			switch entry := item.(type) {
			case string:
				result = append(result, promptSegment{text: entry, user: true, role: "user"})
			case map[string]any:
				role := strings.ToLower(stringValue(entry["role"]))
				if role != "" && !isClientInstructionRole(role) {
					continue
				}
				if content, exists := entry["content"]; exists {
					for _, text := range contentTexts(content) {
						result = append(result, promptSegment{text: text, user: role == "" || role == "user", role: role})
					}
				} else if text := stringValue(entry["text"]); text != "" {
					result = append(result, promptSegment{text: text, user: role == "" || role == "user", role: role})
				} else {
					// Responses function_call / function_call_output items carry no
					// role or content and would otherwise be dropped.
					for _, text := range contentBlockTexts(entry, 0) {
						result = append(result, promptSegment{text: text, user: role == "" || role == "user", role: role})
					}
				}
			}
		}
		return result
	case map[string]any:
		role := strings.ToLower(stringValue(typed["role"]))
		if role != "" && !isClientInstructionRole(role) {
			return nil
		}
		return promptSegmentsForRole(contentTexts(typed["content"]), role)
	default:
		return nil
	}
}

func isClientInstructionRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user", "system", "developer", "assistant", "tool", "model", "function":
		return true
	default:
		return false
	}
}

func extractGemini(value any) []promptSegment {
	var contents []any
	switch typed := value.(type) {
	case []any:
		contents = typed
	case map[string]any:
		contents = []any{typed}
	default:
		return nil
	}
	result := make([]promptSegment, 0, len(contents))
	for _, item := range contents {
		content, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(stringValue(content["role"]))
		if role != "" && !isClientInstructionRole(role) {
			continue
		}
		parts, _ := content["parts"].([]any)
		for _, part := range parts {
			if object, ok := part.(map[string]any); ok {
				if text := stringValue(object["text"]); text != "" {
					result = append(result, promptSegment{text: text, user: role == "" || role == "user", role: role})
				}
				for _, text := range geminiPartTexts(object) {
					result = append(result, promptSegment{text: text, user: role == "" || role == "user", role: role})
				}
			}
		}
	}
	return result
}

func extractGeminiRoot(root map[string]any) []promptSegment {
	if root == nil {
		return nil
	}
	result := extractGeminiSystemInstruction(root["systemInstruction"])
	result = append(result, extractGeminiSystemInstruction(root["system_instruction"])...)
	result = append(result, extractGemini(root["contents"])...)
	result = append(result, extractGemini(root["content"])...)
	result = append(result, extractGeminiInstances(root["instances"])...)
	if requests, ok := root["requests"].([]any); ok {
		for _, item := range requests {
			request, ok := item.(map[string]any)
			if !ok {
				continue
			}
			result = append(result, extractGeminiSystemInstruction(request["systemInstruction"])...)
			result = append(result, extractGeminiSystemInstruction(request["system_instruction"])...)
			result = append(result, extractGemini(request["contents"])...)
			result = append(result, extractGemini(request["content"])...)
			result = append(result, extractGeminiInstances(request["instances"])...)
		}
	}
	return result
}

func extractGeminiSystemInstruction(value any) []promptSegment {
	switch typed := value.(type) {
	case string:
		if text := strings.TrimSpace(typed); text != "" {
			return []promptSegment{{text: text, role: "system"}}
		}
	case map[string]any:
		if parts, ok := typed["parts"].([]any); ok {
			result := make([]promptSegment, 0, len(parts))
			for _, part := range parts {
				if object, ok := part.(map[string]any); ok {
					if text := stringValue(object["text"]); text != "" {
						result = append(result, promptSegment{text: text, role: "system"})
					}
				}
			}
			return result
		}
		return systemPromptSegments(contentTexts(typed))
	case []any:
		segments := extractGemini(typed)
		for index := range segments {
			segments[index].user = false
			segments[index].role = "system"
		}
		return segments
	}
	return nil
}

func extractGeminiInstances(value any) []promptSegment {
	instances, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]promptSegment, 0, len(instances))
	for _, item := range instances {
		if instance, ok := item.(map[string]any); ok {
			if prompt := stringValue(instance["prompt"]); prompt != "" {
				result = append(result, promptSegment{text: prompt, user: true, role: "user"})
			}
		}
	}
	return result
}

func extractMediaPrompts(root map[string]any) []string {
	if root == nil {
		return nil
	}
	result := make([]string, 0, 4)
	seen := map[string]struct{}{}
	var walk func(any, string)
	walk = func(value any, key string) {
		switch typed := value.(type) {
		case map[string]any:
			keys := make([]string, 0, len(typed))
			for childKey := range typed {
				keys = append(keys, childKey)
			}
			sort.Strings(keys)
			for _, childKey := range keys {
				walk(typed[childKey], childKey)
			}
		case []any:
			for _, item := range typed {
				walk(item, key)
			}
		case string:
			if !isMediaPromptKey(key) || looksLikeMediaPayload(typed) {
				return
			}
			text := strings.TrimSpace(typed)
			if text == "" {
				return
			}
			if _, duplicate := seen[text]; duplicate {
				return
			}
			seen[text] = struct{}{}
			result = append(result, text)
		}
	}
	walk(root, "")
	return result
}

func isMediaPromptKey(key string) bool {
	normalized := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(key)))
	switch normalized {
	case "prompt", "inputprompt", "textprompt", "description", "query", "lyrics", "negativeprompt",
		"positiveprompt", "gptdescriptionprompt", "prompten", "finalprompt", "finalzhprompt",
		"origprompt", "actualprompt", "imageprompt", "input":
		return true
	default:
		return false
	}
}

func looksLikeMediaPayload(value string) bool {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "data:image/") || strings.HasPrefix(lower, "data:video/") ||
		strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return true
	}
	if len(trimmed) >= 256 {
		for _, r := range trimmed {
			alphaNumeric := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
			if !alphaNumeric && r != '+' && r != '/' && r != '=' {
				return false
			}
		}
		return true
	}
	return false
}

// maxContentBlockDepth bounds recursion through nested tool results. The body is
// attacker-supplied, so a deeply nested payload must not drive unbounded
// recursion during extraction.
const maxContentBlockDepth = 6

func contentTexts(value any) []string {
	return contentTextsAtDepth(value, 0)
}

func contentTextsAtDepth(value any, depth int) []string {
	if depth > maxContentBlockDepth {
		return nil
	}
	switch typed := value.(type) {
	case string:
		return []string{typed}
	case []any:
		result := make([]string, 0, len(typed))
		for _, part := range typed {
			object, ok := part.(map[string]any)
			if !ok {
				continue
			}
			result = append(result, contentBlockTexts(object, depth)...)
		}
		return result
	case map[string]any:
		if text := stringValue(typed["text"]); text != "" {
			return []string{text}
		}
	}
	return nil
}

// contentBlockTexts extracts auditable text from one content block.
//
// Tool calls, tool results and reasoning blocks are fully client-controlled in
// an agent loop, so text placed there reached the upstream model while being
// invisible to the auditor — a payload in a tool_result bypassed moderation
// entirely. They are scanned like any other client-supplied text.
func contentBlockTexts(object map[string]any, depth int) []string {
	switch strings.ToLower(stringValue(object["type"])) {
	case "", "text", "input_text", "output_text":
		if text := stringValue(object["text"]); text != "" {
			return []string{text}
		}
	case "thinking", "reasoning":
		for _, key := range []string{"thinking", "reasoning", "text"} {
			if text := stringValue(object[key]); text != "" {
				return []string{text}
			}
		}
	case "tool_use", "tool_call", "function_call", "custom_tool_call":
		return toolCallTexts(object)
	case "tool_result", "tool_output", "function_call_output", "custom_tool_call_output", "local_shell_call_output", "mcp_call_output", "mcp_tool_result":
		return toolResultTexts(object, depth)
	case "mcp_call":
		// Responses MCP items carry the call and its result on one item.
		return append(toolCallTexts(object), toolResultTexts(object, depth)...)
	case "local_shell_call":
		if encoded := encodeStructuredValue(object["action"]); encoded != "" {
			return []string{encoded}
		}
	case "document":
		return documentTexts(object, depth)
	case "search_result":
		texts := contentTextsAtDepth(object["content"], depth+1)
		if title := stringValue(object["title"]); title != "" {
			texts = append([]string{title}, texts...)
		}
		return texts
	default:
		return unknownBlockTexts(object, depth)
	}
	return nil
}

// nonTextBlockTypes are content blocks that carry media, encrypted or opaque
// data rather than text a guard can judge. They are skipped outright.
var nonTextBlockTypes = map[string]struct{}{
	"image": {}, "image_url": {}, "input_image": {}, "output_image": {},
	"audio": {}, "input_audio": {}, "output_audio": {},
	"video": {}, "video_url": {}, "file": {}, "input_file": {},
	"redacted_thinking": {}, "container_upload": {},
}

// opaqueBlockKeys are fields of an unrecognized block that hold identifiers,
// signatures or metadata rather than prose.
var opaqueBlockKeys = map[string]struct{}{
	"type": {}, "id": {}, "tool_use_id": {}, "call_id": {}, "signature": {},
	"encrypted_content": {}, "cache_control": {}, "media_type": {}, "mime_type": {}, "status": {},
}

// unknownBlockTexts collects the string values of a content block type this
// extractor does not recognize. Whatever is in the block reaches the model and
// is client controlled; dropping types it did not know let a request whose only
// text sat in such a block (an MCP result, a newer server-tool block) pass as
// "no prompt text" even with the audit failing closed. Identifiers, signatures
// and media/opaque payloads are skipped.
func unknownBlockTexts(object map[string]any, depth int) []string {
	if _, skip := nonTextBlockTypes[strings.ToLower(stringValue(object["type"]))]; skip {
		return nil
	}
	return collectBlockStrings(object, depth, nil)
}

func collectBlockStrings(value any, depth int, texts []string) []string {
	if depth > maxContentBlockDepth {
		return texts
	}
	switch typed := value.(type) {
	case string:
		if text := strings.TrimSpace(typed); text != "" && !looksLikeMediaPayload(text) {
			texts = append(texts, text)
		}
	case []any:
		for _, item := range typed {
			texts = collectBlockStrings(item, depth+1, texts)
		}
	case map[string]any:
		for _, key := range sortedJSONKeys(typed) {
			if _, skip := opaqueBlockKeys[strings.ToLower(key)]; skip {
				continue
			}
			texts = collectBlockStrings(typed[key], depth+1, texts)
		}
	}
	return texts
}

// documentTexts reads the text an Anthropic document block feeds the model:
// its title and context, plus a plain-text or content-block source. Base64 and
// URL sources (PDFs, remote files) are deliberately skipped: a text guard
// cannot judge them, and expanding them would flood the audit call.
func documentTexts(object map[string]any, depth int) []string {
	texts := make([]string, 0, 3)
	for _, key := range []string{"title", "context"} {
		if text := stringValue(object[key]); text != "" {
			texts = append(texts, text)
		}
	}
	source, _ := object["source"].(map[string]any)
	switch strings.ToLower(stringValue(source["type"])) {
	case "text":
		if data := stringValue(source["data"]); data != "" {
			texts = append(texts, data)
		}
	case "content":
		texts = append(texts, contentTextsAtDepth(source["content"], depth+1)...)
	}
	return texts
}

// toolCallTexts renders a tool invocation as auditable text. Anthropic puts a
// JSON object in "input"; OpenAI puts a JSON string in "arguments".
func toolCallTexts(object map[string]any) []string {
	parts := make([]string, 0, 2)
	if name := stringValue(object["name"]); name != "" {
		parts = append(parts, "tool: "+name)
	}
	if arguments := stringValue(object["arguments"]); arguments != "" {
		parts = append(parts, arguments)
	} else if encoded := encodeStructuredValue(object["input"]); encoded != "" {
		parts = append(parts, encoded)
	} else if encoded := encodeStructuredValue(object["args"]); encoded != "" {
		parts = append(parts, encoded)
	}
	if len(parts) == 0 {
		return nil
	}
	return []string{strings.Join(parts, "\n")}
}

func toolResultTexts(object map[string]any, depth int) []string {
	for _, key := range []string{"content", "output", "result", "response"} {
		value, exists := object[key]
		if !exists || value == nil {
			continue
		}
		if texts := contentTextsAtDepth(value, depth+1); len(texts) > 0 {
			return texts
		}
		if encoded := encodeStructuredValue(value); encoded != "" {
			return []string{encoded}
		}
	}
	return nil
}

// encodeStructuredValue renders a non-string tool payload as compact JSON so it
// can be scanned as text.
func encodeStructuredValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(encoded))
	switch text {
	case "", "null", "{}", "[]", `""`:
		return ""
	}
	return text
}

// messageToolCallTexts reads OpenAI chat-completions tool calls, which live on
// the message rather than inside its content array.
func messageToolCallTexts(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			continue
		}
		target := object
		if function, ok := object["function"].(map[string]any); ok {
			target = function
		}
		result = append(result, toolCallTexts(target)...)
	}
	return result
}

// geminiPartTexts reads the non-text Gemini parts that still reach the model as
// text: functionCall / functionResponse, whose shape differs from both
// Anthropic and OpenAI, and the code-execution pair.
func geminiPartTexts(object map[string]any) []string {
	result := make([]string, 0, 2)
	for _, key := range []string{"functionCall", "function_call"} {
		if call, ok := object[key].(map[string]any); ok {
			result = append(result, toolCallTexts(call)...)
		}
	}
	for _, key := range []string{"functionResponse", "function_response"} {
		if response, ok := object[key].(map[string]any); ok {
			result = append(result, toolResultTexts(response, 0)...)
		}
	}
	for _, key := range []string{"executableCode", "executable_code"} {
		if code, ok := object[key].(map[string]any); ok {
			if text := stringValue(code["code"]); text != "" {
				result = append(result, text)
			}
		}
	}
	for _, key := range []string{"codeExecutionResult", "code_execution_result"} {
		if outcome, ok := object[key].(map[string]any); ok {
			if text := stringValue(outcome["output"]); text != "" {
				result = append(result, text)
			}
		}
	}
	return result
}

func normalizeSegmentsLatestUserFirst(values []promptSegment) []string {
	normalized := normalizedPromptSegments(values)
	if len(normalized) == 0 {
		return nil
	}
	priorityIndex := len(normalized) - 1
	for index := len(normalized) - 1; index >= 0; index-- {
		if isUserSegment(normalized[index]) {
			priorityIndex = index
			break
		}
	}
	result := make([]string, 0, len(normalized))
	result = append(result, normalized[priorityIndex].text)
	for index, segment := range normalized {
		if index != priorityIndex {
			result = append(result, segment.text)
		}
	}
	return result
}

// blockingSegmentsLatestUserAndPreviousOutput limits synchronous guard input to
// the current user turn and the nearest preceding assistant/model turn. It is
// deliberately opt-in because full transcript scanning remains stronger at
// finding client-controlled content placed in older or non-user messages.
func blockingSegmentsLatestUserAndPreviousOutput(values []promptSegment, turnScanRunes int) []string {
	normalized := normalizedPromptSegments(values)
	latestUserStart := latestUserSegmentStart(normalized)
	if latestUserStart < 0 {
		// A request without user content cannot be narrowed safely. Preserve the
		// established full-snapshot behavior for unusual protocol payloads.
		return normalizeSegmentsLatestUserFirst(values)
	}
	latestUserEnd := latestUserStart
	for latestUserEnd < len(normalized) && isUserSegment(normalized[latestUserEnd]) {
		latestUserEnd++
	}
	currentUserText := make([]string, 0, latestUserEnd-latestUserStart)
	for _, segment := range normalized[latestUserStart:latestUserEnd] {
		currentUserText = append(currentUserText, segment.text)
	}
	// A single client turn may have several text content parts. Keep it in one
	// priority segment so every part of the latest input is scanned before the
	// prior output begins.
	selected := []promptSegment{{
		text: sampleTurnForScan(strings.Join(currentUserText, "\n\n"), turnScanRunes),
		user: true, role: "user",
	}}
	// An OpenAI-style agent loop keeps appending assistant tool calls and
	// role:"tool" outputs after the user's last message, so the request ends in
	// them rather than in a user turn. They are the newest client-controlled text
	// in the request (a tool output can carry a fetched page verbatim), so they
	// are scanned too, under the same per-turn budget. Anthropic and Gemini put
	// tool results inside the user turn, which leaves this empty for them.
	if latestUserEnd < len(normalized) {
		trailing := make([]string, 0, len(normalized)-latestUserEnd)
		for _, segment := range normalized[latestUserEnd:] {
			trailing = append(trailing, segment.text)
		}
		selected = append(selected, promptSegment{
			text: sampleTurnForScan(strings.Join(trailing, "\n\n"), turnScanRunes),
			role: "tool",
		})
	}
	for index := latestUserStart - 1; index >= 0; index-- {
		if !isAssistantOutputSegment(normalized[index]) {
			continue
		}
		start := index
		for start > 0 && isAssistantOutputSegment(normalized[start-1]) {
			start--
		}
		selected = append(selected, trimAssistantContext(normalized[start:index+1])...)
		break
	}
	return promptSegmentTexts(selected)
}

// sampleTurnForScan keeps both ends of an oversized turn. Injected instructions
// sit where a reader — human or model — actually looks: an override at the top
// or an appended directive at the bottom. The middle of a build log is repeated
// compiler warnings. The elision marker is included so the audit model sees a
// deliberate cut rather than a sentence that stops mid-word.
//
// A limit of zero or less disables sampling and returns the turn whole.
func sampleTurnForScan(text string, limit int) string {
	if limit < MinTurnScanRunes {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	half := limit / 2
	omitted := len(runes) - 2*half
	return string(runes[:half]) +
		"\n…[中间 " + strconv.Itoa(omitted) + " 字符已省略]…\n" +
		string(runes[len(runes)-half:])
}

// blockingAssistantContextRunes caps how much of the preceding model turn is
// scanned. The prior output is carried only so a terse follow-up — "继续",
// "实测没有" — can be understood; it is never the thing being judged, and the
// shipped prompts tell the model as much. Sending it whole meant paying for
// thousands of characters of text the auditor was explicitly instructed to
// ignore, and on a long reply it dwarfed the user turn it was there to explain.
const blockingAssistantContextRunes = 500

// trimAssistantContext keeps the tail of the preceding model turn. The tail is
// what a follow-up refers to: a user answering "实测没有" is responding to how
// the reply ended, not how it opened.
func trimAssistantContext(segments []promptSegment) []promptSegment {
	budget := blockingAssistantContextRunes
	trimmed := make([]promptSegment, 0, len(segments))
	// Walk backwards so the budget is spent on the newest text first.
	for index := len(segments) - 1; index >= 0 && budget > 0; index-- {
		segment := segments[index]
		runes := []rune(segment.text)
		if len(runes) > budget {
			segment.text = string(runes[len(runes)-budget:])
		}
		budget -= len([]rune(segment.text))
		trimmed = append(trimmed, segment)
	}
	// Restore chronological order; the reversal above was only for budgeting.
	for left, right := 0, len(trimmed)-1; left < right; left, right = left+1, right-1 {
		trimmed[left], trimmed[right] = trimmed[right], trimmed[left]
	}
	return trimmed
}

// normalizedPromptSegments trims and drops empty segments. It also strips NUL:
// the priority separator is built from NUL bytes, so a client that embedded it
// in prompt text could cut its own prompt into context-free fragments (or into
// thousands of sequential guard calls), and PostgreSQL TEXT/JSONB reject NUL in
// the event and job rows built from this text. A NUL carries no meaning a guard
// needs, so removing it only from the audited copy changes nothing upstream.
func normalizedPromptSegments(values []promptSegment) []promptSegment {
	normalized := make([]promptSegment, 0, len(values))
	for _, value := range values {
		value.text = strings.TrimSpace(strings.ReplaceAll(value.text, "\x00", ""))
		value.text = sanitizePromptAuditText(value.text)
		if value.text != "" {
			normalized = append(normalized, value)
		}
	}
	return normalized
}

func latestUserSegmentStart(values []promptSegment) int {
	latest := -1
	for index := len(values) - 1; index >= 0; index-- {
		if isUserSegment(values[index]) {
			latest = index
			break
		}
	}
	for latest > 0 && isUserSegment(values[latest-1]) {
		latest--
	}
	return latest
}

func isUserSegment(segment promptSegment) bool {
	return segment.user || segment.role == "user"
}

func isAssistantOutputSegment(segment promptSegment) bool {
	return segment.role == "assistant" || segment.role == "model"
}

func promptSegmentTexts(values []promptSegment) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, value.text)
	}
	return result
}

func buildPrioritizedScanText(segments []string) (scanText string, metadataText string) {
	metadataText = strings.Join(segments, "\n\n")
	if len(segments) <= 1 {
		return metadataText, metadataText
	}
	return segments[0] + promptAuditPrioritySeparator + strings.Join(segments[1:], "\n\n"), metadataText
}

func promptSegmentsForRole(texts []string, role string) []promptSegment {
	result := make([]promptSegment, 0, len(texts))
	for _, text := range texts {
		result = append(result, promptSegment{text: text, user: role == "" || role == "user", role: role})
	}
	return result
}

func userPromptSegments(texts []string) []promptSegment {
	return promptSegmentsForRole(texts, "user")
}

func systemPromptSegments(texts []string) []promptSegment {
	return promptSegmentsForRole(texts, "system")
}

func RedactPreview(value string, maxRunes int) string {
	// Everything RedactPreview returns is persisted (previews, guard reasons,
	// scanner evidence), and PostgreSQL rejects NUL in TEXT and JSONB.
	if strings.IndexByte(value, 0) >= 0 {
		value = strings.ReplaceAll(value, "\x00", "")
	}
	// ReplaceAllString copies even an unchanged input. Most prompts do not
	// match these patterns, so avoid ten full-text allocations just to build a
	// short preview. Preserve the replacement order and complete-input matching.
	if bearerPattern.MatchString(value) {
		value = bearerPattern.ReplaceAllString(value, "Bearer ***")
	}
	if apiKeyPattern.MatchString(value) {
		value = apiKeyPattern.ReplaceAllStringFunc(value, func(match string) string {
			if index := strings.IndexAny(match, ":= \t"); index >= 0 {
				return match[:index+1] + "***"
			}
			return "***"
		})
	}
	if canaryPattern.MatchString(value) {
		value = canaryPattern.ReplaceAllString(value, "${1}***")
	}
	if emailPattern.MatchString(value) {
		value = emailPattern.ReplaceAllString(value, "***@***")
	}
	if phonePattern.MatchString(value) {
		value = phonePattern.ReplaceAllString(value, "***PHONE***")
	}
	return TrimRunes(value, maxRunes)
}

// BuildPromptPreview stores only a short, non-recoverable head of sanitized
// input. Ordinary confidential prompts must not land nearly intact in PostgreSQL
// or the admin UI merely because no secret regex matched.
func BuildPromptPreview(value string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = DefaultPromptPreviewMaxRunes
	}
	redacted := strings.TrimSpace(RedactPreview(value, maxRunes))
	if redacted == "" {
		return ""
	}
	runes := []rune(redacted)
	hadTruncation := strings.HasSuffix(redacted, "…")
	if hadTruncation && len(runes) > 0 {
		runes = runes[:len(runes)-1]
	}
	if len(runes) == 0 {
		return "***…"
	}
	// Short unlabelled secrets would otherwise leak a recoverable prefix (e.g.
	// 20 runes → 5 visible). Fully withhold anything below the keep threshold.
	const minLengthForPartialPreview = 32
	if len(runes) < minLengthForPartialPreview {
		if hadTruncation {
			return "***…"
		}
		return "***"
	}
	// Keep at most a quarter of the already-truncated text, and never more than
	// 24 runes, so the majority of prompt content is withheld by default.
	keep := len(runes) / 4
	if keep > 24 {
		keep = 24
	}
	preview := string(runes[:keep]) + "***"
	if hadTruncation || keep < len(runes) {
		preview += "…"
	}
	return preview
}

// BuildFullPrompt returns the complete prompt text for audit-event storage and
// admin review, without redaction. NUL bytes are stripped because PostgreSQL
// TEXT rejects them, and the result is capped at maxRunes.
func BuildFullPrompt(value string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = DefaultFullPromptMaxRunes
	}
	value = strings.ReplaceAll(value, "\x00", "")
	return TrimRunes(strings.TrimSpace(value), maxRunes)
}

// FullPromptFromScanText reconstructs the display prompt from the worker scan
// payload. buildPrioritizedScanText inserts exactly one priority separator
// between the prioritized segment and the remainder, so replacing it with the
// metadata joiner yields the original multi-segment text.
func FullPromptFromScanText(scanText string) string {
	return BuildFullPrompt(strings.ReplaceAll(scanText, promptAuditPrioritySeparator, "\n\n"), DefaultFullPromptMaxRunes)
}

func TrimRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for index := range value {
		if count == limit {
			// Decode only the retained prefix. Converting the entire prompt to
			// []rune just to keep 96/65536 runes allocates four bytes per rune.
			// Keep the old replacement behavior for invalid UTF-8 prefixes.
			prefix := value[:index]
			if utf8.ValidString(prefix) {
				return prefix + "…"
			}
			return string([]rune(prefix)) + "…"
		}
		count++
	}
	return value
}

func stringValue(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func cloneInt64Ptr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
