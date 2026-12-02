package upstream

import "strings"

// IsGatewayTransientMessage 识别华为平台侧「与账号无关」的抖动。
//
// 这类错误换账号重试拿到的是一模一样的响应，因此既不能冷却账号，也不能把模型
// 标记为对该账号不可用（那会让模型被下架整整 30 分钟）。
//
// 目前覆盖两类（都是线上实测踩过的）：
//   - APIG 网关「接口不存在/未发布」：InferHub.APIG.0101.404
//   - 华为云 WAF 风控页：InferHub.MaaS.003002002.502 + CloudWAF HTML
//     （「访问被拦截！」，2026-12-01 01:19 / 01:38 两波把整池账号各冷却 10 分钟）
func IsGatewayTransientMessage(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "inferhub.apig.0101.404") ||
		strings.Contains(low, "the api does not exist or has not been published") ||
		(strings.Contains(low, "inferhub.maas.003002002.502") &&
			(strings.Contains(low, "cloudwaf") || strings.Contains(msg, "访问被拦截")))
}

// isGateway404 只认「接口不存在/未发布」这一类 404。
// 福利路由降级只在这种错误上做：它是「这个模型 + 这个路由头」的组合失效，
// 换成无头路由就能通；WAF 拦截换头也没用，不能拿来当降级依据。
func isGateway404(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "inferhub.apig.0101.404") ||
		strings.Contains(low, "the api does not exist or has not been published")
}
