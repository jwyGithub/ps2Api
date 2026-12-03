package provider

import (
	"encoding/json"
	"fmt"
	"strings"
)

// desktopLocalModeExcludedTools 出站排除工具清单（94 个，2026-12-03 更新）。
// 构成：12.35.2 真机抓包 71 个（上游实测接受的骨架）+ 12.39.3 本地 bundle
// （ai-chat-d822623c590e6a03，getToolsForLLM 排除逻辑逆向）新增的 browser 组
// 14 个（_postman_exclude_from_platforms:"browser"）+ insights LD 组 9 个
// （launchdarkly flag 未开启即排除，真机形态）。
// 功能性依据不变：网关无 executeShellCommand/readFile 等本地 handler，模型
// 直调原生工具会 tool_use_error 死循环（2026-09-29 线上 75 连挂教训）——
// 排除清单同时是指纹对齐与死循环防护。
// 12.39.3 目录 readFile/createFile 等虽不带排除注解（真机有本地实现），
// 网关侧仍排除——功能性优先。
var desktopLocalModeExcludedTools = []string{
	"addDatasetSource",
	"analyzeCollectionRunWithSimulationResults",
	"askContextGraph",
	"askUser",
	"attachDatasetToScenario",
	"browserTakeScreenshot",
	"browser_click",
	"browser_evaluate",
	"browser_fill_form",
	"browser_handle_dialog",
	"browser_navigate",
	"browser_navigate_back",
	"browser_press_key",
	"browser_select_option",
	"browser_snapshot",
	"browser_type",
	"browser_wait_for",
	"checkInsightsEnabled",
	"checkMockServerSlugAvailability",
	"checkSimulationSlugAvailability",
	"clearDatasetInputMapping",
	"clearMockServerSession",
	"configureScenarios",
	"createCloudCodeMock",
	"createCloudSimulation",
	"createDataset",
	"createDatasetView",
	"createFile",
	"createSimulationConfig",
	"deleteCloudCodeMock",
	"deleteCloudSimulation",
	"deleteDataset",
	"deleteDatasetView",
	"deleteMockServer",
	"deleteMockServerStateKey",
	"deleteSimulation",
	"deployMockServer",
	"editDatasetSource",
	"editFile",
	"executeShellCommand",
	"getBrowserInteractions",
	"getCloudCodeMock",
	"getCloudMockServer",
	"getCloudSimulation",
	"getCloudSimulationLogs",
	"getCollectionRunWithSimulationResults",
	"getDatasetSchema",
	"getEndpointsByServiceFromInsights",
	"getInsightsEndpointsAnalysis",
	"getInsightsProjectSummary",
	"getMockServerLogs",
	"getMockServerState",
	"getReproducibleRequestAsCurlFromInsights",
	"getReproducibleRequestsFromInsights",
	"getRequestToReproduceFromInsights",
	"getSimulationConfig",
	"insertDatasetRows",
	"listCloudCodeMocks",
	"listCloudMockServers",
	"listCloudSimulations",
	"listDatasets",
	"listDirectory",
	"listSimulations",
	"modifyDatasetView",
	"openBrowserPage",
	"previewDataset",
	"publishMockToCloud",
	"queryDatasetView",
	"readDatasetRunForScenario",
	"readFile",
	"refreshDatasource",
	"removeDatasetSource",
	"runCollectionWithSimulation",
	"runFlowWithDataset",
	"runQuery",
	"searchInFiles",
	"searchInsightsEndpoint",
	"sendRequest",
	"setDatasetInputLiteral",
	"setDatasetInputMapping",
	"setMockServerEnableSession",
	"showRichOutput",
	"startCloudSimulation",
	"startSimulation",
	"stopCloudSimulation",
	"stopSimulation",
	"stopSimulationCollectionRun",
	"testDatasourceConnection",
	"unpublishMockServer",
	"updateCloudCodeMock",
	"updateCloudSimulation",
	"updateMockServer",
	"updateSimulationConfig",
	"validateMockForCloud",
}

// desktopExcludedTools 是旧 api_catalog Web 分支曾用的 excludedTools 清单。Web 分支已切回
// workspace_v12 三元组(excludedTools 对齐真实浏览器的 ["askUser"]),此清单目前未被引用,
// 仅保留作参考/回滚依据。
var desktopExcludedTools = []string{
	"listDatasets", "createDataset", "previewDataset", "queryDatasetView", "deleteDataset",
	"getDatasetSchema", "createDatasetView", "deleteDatasetView", "runQuery", "insertDatasetRows",
	"modifyDatasetView", "refreshDatasource", "addDatasetSource", "editDatasetSource",
	"removeDatasetSource", "testDatasourceConnection", "listCloudMocks", "getCloudMock",
	"getCloudMockLogs", "renameCloudMock", "deleteCloudMock", "checkMockSlugAvailability",
	"createCloudMock", "listWorkspaceDocs", "getWorkspaceDoc", "createWorkspaceDoc",
	"updateWorkspaceDoc", "deleteWorkspaceDoc", "askUser",
}

type nativeToolResponse struct {
	conversationID string
	groupID        string
	responses      []map[string]interface{}
}

// tailToolCallsUntracked 判断待处理的 tool-tail 是否全部是「签发时无 groupID」的调用
// （thirdParty/proxy-tools 模式，服务端不跟踪 pending 状态）。这类调用无法走 TOOL_RESPONSE，
// 但 USER_QUERY 续用原会话是安全的——服务端没有挂起待响应的工具调用，续用可让上下文在
// 服务端累积，避免每轮冷启动全历史折叠重放。
// 返回 false 的情形（native 调用、或重启后注册表丢失的未知调用）维持旧的清空重放行为。
func (p *Provider) tailToolCallsUntracked(accountID int64, messages []ChatMessage) bool {
	toolIdx := toolTailIndex(messages)
	if toolIdx < 0 {
		return false
	}
	any := false
	for i := toolIdx; i >= 0; i-- {
		msg := messages[i]
		if msg.Role == "tool" {
			if msg.ToolCallID == "" || !p.toolGroupUntracked(accountID, msg.ToolCallID) {
				return false
			}
			any = true
			continue
		}
		if !isAnthropicToolResult(msg) {
			break
		}
		var blocks []map[string]interface{}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return false
		}
		for _, b := range blocks {
			if b["type"] != "tool_result" {
				continue
			}
			id, _ := b["tool_use_id"].(string)
			if id == "" || !p.toolGroupUntracked(accountID, id) {
				return false
			}
			any = true
		}
	}
	return any
}

func (p *Provider) nativeToolResponse(accountID int64, messages []ChatMessage) (nativeToolResponse, bool) {
	toolIdx := toolTailIndex(messages)
	if toolIdx < 0 {
		return nativeToolResponse{}, false
	}
	response := nativeToolResponse{conversationID: p.LookupConversation(accountID, messages)}
	if response.conversationID == "" {
		return nativeToolResponse{}, false
	}
	add := func(toolCallID, content string, failed bool) bool {
		groupID := p.lookupToolGroup(accountID, toolCallID)
		if groupID == "" {
			return false
		}
		if response.groupID == "" {
			response.groupID = groupID
		} else if response.groupID != groupID {
			return false
		}
		status := "SUCCESS"
		if failed {
			status = "FAILED"
		}
		payload := strings.TrimSpace(content)
		// 中和必须在 wrap 的 json.Marshal 之前：marshal 会把 < 转成 "<" 字面量
		// 转义序列，裸文本正则对此失明（实测 tool result 的 403 泄漏根因）。
		if wafNeutralizeEnabled() {
			payload = wafNeutralize(payload)
		}
		if !json.Valid([]byte(payload)) {
			encoded, _ := json.Marshal(map[string]string{"status": status, "message": payload})
			payload = string(encoded)
		}
		entry := map[string]interface{}{
			"toolCallId":          toolCallID,
			"content":             payload,
			"toolResponseSummary": safeToolResponseSummary(status, content),
			"toolResponseStatus":  status,
		}
		if failed {
			entry["toolResponseFailureType"] = "UNHANDLED_ERROR"
		}
		response.responses = append([]map[string]interface{}{entry}, response.responses...)
		return true
	}
	for i := toolIdx; i >= 0; i-- {
		msg := messages[i]
		if msg.Role == "tool" {
			content := ExtractText(msg.Content)
			failed := strings.Contains(content, "<tool_use_error>")
			if !failed {
				var result struct {
					Status  string `json:"status"`
					IsError bool   `json:"is_error"`
				}
				if json.Unmarshal([]byte(content), &result) == nil {
					failed = result.IsError || strings.EqualFold(result.Status, "FAILED") || strings.EqualFold(result.Status, "ERROR")
				}
			}
			if !add(msg.ToolCallID, content, failed) {
				return nativeToolResponse{}, false
			}
			continue
		}
		if !isAnthropicToolResult(msg) {
			break
		}
		var blocks []map[string]interface{}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return nativeToolResponse{}, false
		}
		for i := len(blocks) - 1; i >= 0; i-- {
			block := blocks[i]
			if block["type"] != "tool_result" {
				continue
			}
			toolCallID, _ := block["tool_use_id"].(string)
			failed, _ := block["is_error"].(bool)
			if toolCallID == "" || !add(toolCallID, toolResultText(block["content"]), failed) {
				return nativeToolResponse{}, false
			}
		}
	}
	return response, len(response.responses) > 0 && response.groupID != ""
}

// safeToolResponseSummary mirrors Postman's short native summaries without copying
// source code, HTML, commands, or other tool output into a second request field.
func safeToolResponseSummary(status, content string) string {
	return fmt.Sprintf("Tool result: %s, %d bytes", status, len(content))
}
