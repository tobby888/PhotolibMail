package main

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	templateCodeSharedLayout   = "SHARED_LAYOUT"
	templateCodeWorklogSubmit  = "photolib.worklog.submitted"
	templateCodeWorklogApprove = "photolib.worklog.approved"
	templateCodeSettlement     = "photolib.settlement"
	templateCodeStatsExport    = "photolib.statistics.export"
	templateCodeDeplytDeploy   = "deplyt.deploy.succeeded"
	templateCodeDeplytSwitch   = "deplyt.switch.succeeded"
	templateCodeCustomMessage  = "custom.message"
	templateCodeIdpVerify      = "idp.register.verification"
	templateCodeIdpReset       = "idp.password.reset"

	logoContentID      = "brand-logo"
	maxTemplateSubject = 200
	maxTemplateHTML    = 200_000
	layoutContentSlot  = "{{content}}"
)

//go:embed templates/*.html
var builtinTemplateFiles embed.FS

var (
	fullDocPattern    = regexp.MustCompile(`(?is)^\s*(?:<!doctype\s+html\b|<html\b)`)
	tableRowPattern   = regexp.MustCompile(`(?is)^\s*<tr\b`)
	varTokenPattern   = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_]+)\s*\}\}`)
	openTagPattern    = regexp.MustCompile(`\{\{#\s*([A-Za-z0-9_]+)\s*\}\}`)
	lineBreakPattern  = regexp.MustCompile(`[\r\n]+`)
	multiSpacePattern = regexp.MustCompile(`[ \t]+`)
)

type templateVariableDef struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	IsHTML      bool   `json:"isHtml,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

type builtinTemplateDef struct {
	Code           string                `json:"code"`
	Category       string                `json:"category"` // "layout", "photolib", "deplyt", "idp", "custom"
	Name           string                `json:"name"`
	Description    string                `json:"description"`
	DefaultSubject string                `json:"defaultSubject"`
	File           string                `json:"-"`
	IsLayout       bool                  `json:"isLayout"`
	Variables      []templateVariableDef `json:"variables"`
	SampleValues   map[string]string     `json:"-"`
}

type storedTemplate struct {
	Code          string    `json:"code"`
	Subject       string    `json:"subject"`
	HTML          string    `json:"html"`
	Customized    bool      `json:"customized"`
	UpdatedBy     string    `json:"updatedBy,omitempty"`
	UpdatedByName string    `json:"updatedByName,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
	Version       int       `json:"version"`
}

type templateDetailView struct {
	Code           string                `json:"code"`
	Category       string                `json:"category"`
	Name           string                `json:"name"`
	Description    string                `json:"description"`
	IsLayout       bool                  `json:"isLayout"`
	Subject        string                `json:"subject"`
	HTML           string                `json:"html"`
	DefaultSubject string                `json:"defaultSubject"`
	DefaultHTML    string                `json:"defaultHtml"`
	Customized     bool                  `json:"customized"`
	UpdatedByName  string                `json:"updatedByName,omitempty"`
	UpdatedAt      *time.Time            `json:"updatedAt,omitempty"`
	Version        int                   `json:"version"`
	Variables      []templateVariableDef `json:"variables"`
	Warnings       []string              `json:"warnings"`
}

type renderedMail struct {
	Subject      string        `json:"subject"`
	HTML         string        `json:"html"`
	PlainText    string        `json:"plainText"`
	InlineImages []inlineImage `json:"-"`
	Warnings     []string      `json:"warnings,omitempty"`
}

const (
	renderTargetEmail   = "EMAIL"
	renderTargetPreview = "PREVIEW"
	renderTargetInbox   = "INBOX"
)

var builtinTemplates = []builtinTemplateDef{
	{
		Code:           templateCodeSharedLayout,
		Category:       "layout",
		Name:           "公共邮件版式",
		Description:    "全生态所有邮件共用的外层版式（品牌图标、名称、标语与页脚），通过 {{content}} 包裹具体内容。",
		DefaultSubject: "",
		File:           "templates/shared-layout.html",
		IsLayout:       true,
		Variables: []templateVariableDef{
			{Name: "siteName", Label: "品牌名称"},
			{Name: "siteSlogan", Label: "品牌标语"},
			{Name: "logo", Label: "品牌图标（内嵌图片）", IsHTML: true},
			{Name: "logoSrc", Label: "品牌图标地址"},
			{Name: "content", Label: "邮件正文插槽（必填且仅出现一次）", IsHTML: true, Required: true},
		},
	},
	{
		Code:           templateCodeWorklogSubmit,
		Category:       "photolib",
		Name:           "PhotoLib · 工时申报成功",
		Description:    "成员通过上传链接提交工时后自动发送的确认邮件。",
		DefaultSubject: "【{{siteName}}】工时申报成功：{{projectTitle}}",
		File:           "templates/photolib-worklog-submitted.html",
		Variables: []templateVariableDef{
			{Name: "recipientName", Label: "收件人姓名", Required: true},
			{Name: "projectTitle", Label: "选题项目名称", Required: true},
			{Name: "workDate", Label: "工作日期", Required: true},
			{Name: "shootingTime", Label: "拍摄时长"},
			{Name: "retouchingTime", Label: "修图时长"},
			{Name: "totalTime", Label: "合计时长"},
			{Name: "reason", Label: "申报原由（工时备注）"},
			{Name: "submitIp", Label: "申报 IP"},
			{Name: "userAgent", Label: "申报浏览器 User-Agent"},
			{Name: "siteName", Label: "品牌名称"},
			{Name: "siteUrl", Label: "站点地址"},
		},
		SampleValues: map[string]string{
			"recipientName":  "示例成员",
			"projectTitle":   "校园运动会（示例）",
			"workDate":       "2026-10-18",
			"shootingTime":   "1 小时 30 分钟",
			"retouchingTime": "30 分钟",
			"totalTime":      "2 小时",
			"reason":         "负责比赛现场拍摄并整理赛后照片",
			"submitIp":       "192.0.2.10",
			"userAgent":      "Mozilla/5.0 (示例浏览器)",
		},
	},
	{
		Code:           templateCodeWorklogApprove,
		Category:       "photolib",
		Name:           "PhotoLib · 工时审核通过",
		Description:    "部长或管理员审核通过上传链接工时后发送的通知邮件。",
		DefaultSubject: "【{{siteName}}】工时审核通过：{{projectTitle}}",
		File:           "templates/photolib-worklog-approved.html",
		Variables: []templateVariableDef{
			{Name: "recipientName", Label: "收件人姓名", Required: true},
			{Name: "projectTitle", Label: "选题项目名称", Required: true},
			{Name: "workDate", Label: "工作日期", Required: true},
			{Name: "shootingTime", Label: "拍摄时长"},
			{Name: "retouchingTime", Label: "修图时长"},
			{Name: "totalTime", Label: "合计时长"},
			{Name: "reason", Label: "申报原由（工时备注）"},
			{Name: "reviewerName", Label: "审核人姓名"},
			{Name: "siteName", Label: "品牌名称"},
			{Name: "siteUrl", Label: "站点地址"},
		},
		SampleValues: map[string]string{
			"recipientName":  "示例成员",
			"projectTitle":   "校园运动会（示例）",
			"workDate":       "2026-10-18",
			"shootingTime":   "1 小时 30 分钟",
			"retouchingTime": "30 分钟",
			"totalTime":      "2 小时",
			"reason":         "负责比赛现场拍摄并整理赛后照片",
			"reviewerName":   "示例部长",
		},
	},
	{
		Code:           templateCodeSettlement,
		Category:       "photolib",
		Name:           "PhotoLib · 工作清算单",
		Description:    "周期结束时发送给成员的工作清算单（同时用于 PhotoLib 站内信快照和 PDF 导出）。",
		DefaultSubject: "【{{siteName}}】{{recipientName}}的工作清算单（{{periodFrom}} 至 {{periodTo}}）",
		File:           "templates/photolib-settlement.html",
		Variables: []templateVariableDef{
			{Name: "recipientName", Label: "收件人姓名", Required: true},
			{Name: "recipientEmail", Label: "收件人邮箱"},
			{Name: "periodFrom", Label: "清算开始日期", Required: true},
			{Name: "periodTo", Label: "清算结束日期", Required: true},
			{Name: "generatedAt", Label: "生成时间"},
			{Name: "senderName", Label: "发送人姓名"},
			{Name: "siteName", Label: "品牌名称"},
			{Name: "siteSlogan", Label: "品牌标语"},
			{Name: "siteUrl", Label: "站点地址"},
			{Name: "confirmedHours", Label: "已确认合计时长"},
			{Name: "shootingHours", Label: "已确认拍摄时长"},
			{Name: "retouchingHours", Label: "已确认修图时长"},
			{Name: "pendingHours", Label: "待审核时长"},
			{Name: "worklogCount", Label: "工时条数"},
			{Name: "confirmedCount", Label: "已确认工时条数"},
			{Name: "pendingCount", Label: "待审核工时条数"},
			{Name: "rejectedCount", Label: "已退回工时条数"},
			{Name: "adoptedPhotos", Label: "被引照片张数"},
			{Name: "adoptionCount", Label: "被引次数"},
			{Name: "projectCount", Label: "本期结束参与选题数"},
			{Name: "uploadedPhotos", Label: "本期上传照片张数"},
			{Name: "ongoingProjectCount", Label: "进行中选题数"},
			{Name: "ongoingPhotos", Label: "进行中上传张数"},
			{Name: "logo", Label: "品牌图标", IsHTML: true},
			{Name: "summaryCards", Label: "汇总指标卡片（HTML）", IsHTML: true},
			{Name: "projectTable", Label: "参与的选题表格（HTML）", IsHTML: true},
			{Name: "worklogTable", Label: "工时详情表格（HTML）", IsHTML: true},
			{Name: "adoptionTable", Label: "被引详情表格（HTML）", IsHTML: true},
		},
		SampleValues: map[string]string{
			"recipientName":  "示例成员",
			"recipientEmail": "member@example.com",
			"periodFrom":     "2026-10-01",
			"periodTo":       "2026-10-31",
			"generatedAt":    "2026-11-01 09:30",
			"senderName":     "系统管理员",
			"confirmedHours": "4 小时 30 分钟",
			"adoptedPhotos":  "6",
			"summaryCards":   `<div style="padding:12px 16px;background:#f7f9fc;border-radius:10px;border:1px solid #e3e9f0;font-size:13px;color:#1f3b57;">已确认工时：<strong>4 小时 30 分钟</strong> · 被引照片：<strong>6 张</strong> · 参与选题：<strong>3 个</strong></div>`,
			"projectTable":   `<p style="margin:0;font-size:13px;color:#4a5a6a;">• 校园秋季运动会（已结束，本人上传 42 张）</p>`,
			"worklogTable":   `<p style="margin:0;font-size:13px;color:#4a5a6a;">• 2026-10-18 拍摄 3 小时、修图 1 小时 30 分钟（已确认）</p>`,
			"adoptionTable":  `<p style="margin:0;font-size:13px;color:#4a5a6a;">• 开幕式全景.jpg（校官网新闻稿采用）</p>`,
		},
	},
	{
		Code:           templateCodeStatsExport,
		Category:       "photolib",
		Name:           "PhotoLib · 统计导出报告",
		Description:    "数据统计导出后发送给操作人的汇总报告与 Excel 下载链接邮件。",
		DefaultSubject: "【{{siteName}}】统计导出报告（{{periodFrom}} 至 {{periodTo}}）",
		File:           "templates/photolib-statistics-export.html",
		Variables: []templateVariableDef{
			{Name: "recipientName", Label: "收件人姓名", Required: true},
			{Name: "recipientEmail", Label: "收件人邮箱"},
			{Name: "periodFrom", Label: "统计开始日期", Required: true},
			{Name: "periodTo", Label: "统计结束日期", Required: true},
			{Name: "selectedCount", Label: "统计成员人数"},
			{Name: "withRecordsCount", Label: "有记录人数"},
			{Name: "withoutRecordsCount", Label: "无记录人数"},
			{Name: "withoutWorklogCount", Label: "无工时人数"},
			{Name: "worklogRankedCount", Label: "工时上榜人数"},
			{Name: "adoptionRankedCount", Label: "被引上榜人数"},
			{Name: "totalConfirmedHours", Label: "已确认总工时"},
			{Name: "totalAdoptedPhotos", Label: "总被引张数"},
			{Name: "downloadTtlLabel", Label: "下载链接有效期说明"},
			{Name: "downloadExpiresAt", Label: "下载链接过期时间"},
			{Name: "generatedAt", Label: "生成时间"},
			{Name: "siteName", Label: "品牌名称"},
			{Name: "siteSlogan", Label: "品牌标语"},
			{Name: "siteUrl", Label: "站点地址"},
			{Name: "logo", Label: "品牌图标", IsHTML: true},
			{Name: "summaryCards", Label: "汇总指标卡片（HTML）", IsHTML: true},
			{Name: "excelLinks", Label: "Excel 下载链接区（HTML）", IsHTML: true},
			{Name: "worklogRankingTable", Label: "工时排名表（HTML）", IsHTML: true},
			{Name: "adoptionRankingTable", Label: "被引排名表（HTML）", IsHTML: true},
			{Name: "withRecordsSection", Label: "有记录名单（HTML）", IsHTML: true},
			{Name: "withoutRecordsSection", Label: "无记录名单（HTML）", IsHTML: true},
			{Name: "withoutWorklogSection", Label: "无工时名单（HTML）", IsHTML: true},
		},
		SampleValues: map[string]string{
			"recipientName":         "示例部长",
			"periodFrom":            "2026-10-01",
			"periodTo":              "2026-10-31",
			"selectedCount":         "36",
			"generatedAt":           "2026-11-01 10:00",
			"summaryCards":          `<div style="padding:12px 16px;background:#f7f9fc;border-radius:10px;border:1px solid #e3e9f0;font-size:13px;">已确认总工时：<strong>128.5 小时</strong> · 总被引：<strong>94 张</strong></div>`,
			"excelLinks":            `<div style="padding:12px 16px;background:#eef5fb;border-radius:8px;font-size:13px;">共生成 6 份 Excel 报表（预览模式不附带真实下载链接）</div>`,
			"worklogRankingTable":   `<p style="margin:0;font-size:13px;color:#4a5a6a;">1. 张三 — 18.5 小时<br>2. 李四 — 15.0 小时</p>`,
			"adoptionRankingTable":  `<p style="margin:0;font-size:13px;color:#4a5a6a;">1. 王五 — 14 张<br>2. 张三 — 11 张</p>`,
			"withRecordsSection":    `<p style="margin:0;font-size:13px;color:#4a5a6a;">共 28 人</p>`,
			"withoutRecordsSection": `<p style="margin:0;font-size:13px;color:#4a5a6a;">共 8 人</p>`,
			"withoutWorklogSection": `<p style="margin:0;font-size:13px;color:#4a5a6a;">共 10 人</p>`,
		},
	},
	{
		Code:           templateCodeDeplytDeploy,
		Category:       "deplyt",
		Name:           "Deplyt · 部署成功通知",
		Description:    "Deplyt 完成新版本部署（CI 自动部署或手动部署 OSS 制品）并上线成功时自动发送。",
		DefaultSubject: "【Deplyt】PhotoLib 部署成功（{{formatLabel}} · {{artifactName}}）",
		File:           "templates/deplyt-deploy-succeeded.html",
		Variables: []templateVariableDef{
			{Name: "triggerSource", Label: "部署方式（CI 自动部署 / 控制台手动部署）", Required: true},
			{Name: "formatLabel", Label: "运行模式（JAR (JVM) / 原生镜像 (Native)）", Required: true},
			{Name: "artifactName", Label: "制品名称", Required: true},
			{Name: "commit", Label: "提交 Commit"},
			{Name: "runId", Label: "GitHub Run ID"},
			{Name: "operator", Label: "操作人", Required: true},
			{Name: "deploymentId", Label: "部署记录 ID", Required: true},
			{Name: "finishedAt", Label: "完成时间", Required: true},
			{Name: "consoleUrl", Label: "Deplyt 控制台链接"},
			{Name: "siteName", Label: "品牌名称"},
		},
		SampleValues: map[string]string{
			"triggerSource": "GitHub Actions 自动部署",
			"formatLabel":   "原生镜像 (Native)",
			"artifactName":  "photolib-native-18204-linux-amd64.tar.gz",
			"commit":        "9f8e7d6c5b4a",
			"runId":         "1820499123",
			"operator":      "GitHub Actions",
			"deploymentId":  "dep-20261215-01",
			"finishedAt":    "2026-12-15 13:45:12",
			"consoleUrl":    "https://deploy.example.com",
		},
	},
	{
		Code:           templateCodeDeplytSwitch,
		Category:       "deplyt",
		Name:           "Deplyt · 版本切换/回滚成功通知",
		Description:    "Deplyt 在控制台执行版本切换或回滚成功时自动发送。",
		DefaultSubject: "【Deplyt】PhotoLib {{actionLabel}}成功（{{formatLabel}} · {{artifactName}}）",
		File:           "templates/deplyt-switch-succeeded.html",
		Variables: []templateVariableDef{
			{Name: "actionLabel", Label: "操作类型（版本切换 / 版本回滚）", Required: true},
			{Name: "formatLabel", Label: "目标运行模式", Required: true},
			{Name: "artifactName", Label: "目标制品名称", Required: true},
			{Name: "commit", Label: "目标 Commit"},
			{Name: "databaseRestored", Label: "数据库回滚状态", Required: true},
			{Name: "operator", Label: "操作人", Required: true},
			{Name: "deploymentId", Label: "部署记录 ID", Required: true},
			{Name: "finishedAt", Label: "完成时间", Required: true},
			{Name: "consoleUrl", Label: "Deplyt 控制台链接"},
			{Name: "siteName", Label: "品牌名称"},
		},
		SampleValues: map[string]string{
			"actionLabel":      "版本切换",
			"formatLabel":      "JAR (JVM)",
			"artifactName":     "photolib-backend-0.9.8.jar",
			"commit":           "a1b2c3d4e5f6",
			"databaseRestored": "仅切换制品（未回滚数据库）",
			"operator":         "系统管理员 (@admin)",
			"deploymentId":     "dep-20261215-02",
			"finishedAt":       "2026-12-15 14:10:05",
			"consoleUrl":       "https://deploy.example.com",
		},
	},
	{
		Code:           templateCodeIdpVerify,
		Category:       "idp",
		Name:           "PhotolibIdp · 注册邮箱验证码",
		Description:    "新成员在统一认证中心注册时，用于验证邮箱归属的一次性验证码邮件。验证码不会写入主题，也不会保存在发信流水中。",
		DefaultSubject: "【{{siteName}}】注册邮箱验证码",
		File:           "templates/idp-register-verification.html",
		Variables: []templateVariableDef{
			{Name: "code", Label: "邮箱验证码", Required: true},
			{Name: "expiresMinutes", Label: "有效期（分钟）", Required: true},
			{Name: "recipientEmail", Label: "收件邮箱"},
			{Name: "idpUrl", Label: "认证中心地址"},
			{Name: "siteName", Label: "品牌名称"},
		},
		SampleValues: map[string]string{
			"code":           "482913",
			"expiresMinutes": "10",
			"recipientEmail": "member@example.com",
			"idpUrl":         "https://auth.example.com",
		},
	},
	{
		Code:           templateCodeIdpReset,
		Category:       "idp",
		Name:           "PhotolibIdp · 重置登录密码",
		Description:    "成员在统一认证中心通过「忘记密码」申请重置时发送的一次性重置链接邮件。链接不会保存在发信流水中。",
		DefaultSubject: "【{{siteName}}】重置统一认证登录密码",
		File:           "templates/idp-password-reset.html",
		Variables: []templateVariableDef{
			{Name: "recipientName", Label: "收件人姓名", Required: true},
			{Name: "username", Label: "登录账号", Required: true},
			{Name: "resetUrl", Label: "重置密码链接", Required: true},
			{Name: "expiresMinutes", Label: "有效期（分钟）", Required: true},
			{Name: "requestedAt", Label: "申请时间"},
			{Name: "siteName", Label: "品牌名称"},
		},
		SampleValues: map[string]string{
			"recipientName":  "示例成员",
			"username":       "member",
			"resetUrl":       "https://auth.example.com/#reset-password?token=示例链接",
			"expiresMinutes": "30",
			"requestedAt":    "2026-12-16 10:30",
		},
	},
	{
		Code:           templateCodeCustomMessage,
		Category:       "custom",
		Name:           "自定义消息邮件",
		Description:    "管理员与部长在邮件控制台撰写并发送自定义消息时自动套用的内容版式。",
		DefaultSubject: "{{title}}",
		File:           "templates/custom-message.html",
		Variables: []templateVariableDef{
			{Name: "title", Label: "消息标题", Required: true},
			{Name: "recipientName", Label: "收件人姓名（可选）"},
			{Name: "senderName", Label: "发送人姓名"},
			{Name: "sentAt", Label: "发送时间"},
			{Name: "bodyHtml", Label: "消息正文（已安全清洗的 HTML）", IsHTML: true, Required: true},
			{Name: "siteName", Label: "品牌名称"},
			{Name: "siteUrl", Label: "站点地址"},
		},
		SampleValues: map[string]string{
			"title":         "本周五例会及近期拍摄排班提醒",
			"recipientName": "示例成员",
			"senderName":    "张部长",
			"sentAt":        "2026-12-15 14:00",
			"bodyHtml":      `<p style="margin:0 0 10px;">各位同学好，本周五晚 19:00 在活动中心 302 召开例会，请提前确认本周选题上传与工时填报。</p><p style="margin:0;">如有请假请提前联系对应校区负责人。</p>`,
		},
	},
}

var builtinTemplateIndex = func() map[string]builtinTemplateDef {
	m := make(map[string]builtinTemplateDef, len(builtinTemplates))
	for _, def := range builtinTemplates {
		m[def.Code] = def
	}
	return m
}()

func lookupBuiltinTemplate(code string) (builtinTemplateDef, bool) {
	def, ok := builtinTemplateIndex[code]
	return def, ok
}

func defaultTemplateHTML(def builtinTemplateDef) string {
	raw, err := builtinTemplateFiles.ReadFile(def.File)
	if err != nil {
		panic(fmt.Sprintf("missing builtin template %s: %v", def.File, err))
	}
	return string(raw)
}

func validateSharedLayoutHTML(body string) error {
	if strings.TrimSpace(body) == "" {
		return errors.New("请填写公共邮件版式 HTML")
	}
	if len(body) > maxTemplateHTML {
		return errors.New("公共邮件版式太长（上限 20 万字符）")
	}
	first := strings.Index(body, layoutContentSlot)
	if first < 0 || first != strings.LastIndex(body, layoutContentSlot) {
		return errors.New("公共邮件版式必须包含且仅包含一个 {{content}} 正文占位符")
	}
	return nil
}

func wrapWithLayout(layoutHTML, contentHTML string) string {
	if fullDocPattern.MatchString(contentHTML) {
		return contentHTML
	}
	rows := contentHTML
	if !tableRowPattern.MatchString(contentHTML) {
		rows = "<tr><td>" + contentHTML + "</td></tr>"
	}
	return strings.Replace(layoutHTML, layoutContentSlot, rows, 1)
}

func brandingVariables(brand brandSnapshot, preview bool) map[string]string {
	logoSrc := "cid:" + logoContentID
	if preview {
		logoSrc = brand.dataURI()
	}
	title := brand.Title
	if strings.TrimSpace(title) == "" {
		title = "PhotoLib"
	}
	logoHTML := `<img src="` + html.EscapeString(logoSrc) + `" width="44" height="44" alt="` + html.EscapeString(title) +
		`" style="display:block;border:0;outline:none;border-radius:10px;width:44px;height:44px;">`
	return map[string]string{
		"siteName":   title,
		"siteSlogan": brand.Slogan,
		"logoSrc":    logoSrc,
		"logo":       logoHTML,
	}
}

func htmlVariableSet(def builtinTemplateDef) map[string]bool {
	set := map[string]bool{"logo": true}
	for _, v := range def.Variables {
		if v.IsHTML {
			set[v.Name] = true
		}
	}
	return set
}

func knownVariableSet(def builtinTemplateDef) map[string]bool {
	set := map[string]bool{
		"siteName":   true,
		"siteSlogan": true,
		"logo":       true,
		"logoSrc":    true,
	}
	for _, v := range def.Variables {
		set[v.Name] = true
	}
	return set
}

// inspectTemplateWarnings checks for undeclared {{var}} or {{#var}} placeholders.
func inspectTemplateWarnings(def builtinTemplateDef, subject, body string) []string {
	known := knownVariableSet(def)
	seen := make(map[string]bool)
	var warnings []string
	check := func(text string) {
		for _, m := range openTagPattern.FindAllStringSubmatch(text, -1) {
			name := m[1]
			if !known[name] && !seen[name] {
				seen[name] = true
				warnings = append(warnings, fmt.Sprintf("未声明的条件块变量 {{%s}}", name))
			}
		}
		for _, m := range varTokenPattern.FindAllStringSubmatch(text, -1) {
			name := m[1]
			if !known[name] && !seen[name] {
				seen[name] = true
				warnings = append(warnings, fmt.Sprintf("未声明的占位符 {{%s}}", name))
			}
		}
	}
	if !def.IsLayout {
		check(subject)
	}
	check(body)
	return warnings
}

func fillTemplate(tmpl string, values map[string]string, isHTML bool, htmlVars map[string]bool) string {
	if tmpl == "" {
		return ""
	}
	withSections := expandSections(tmpl, values)
	return varTokenPattern.ReplaceAllStringFunc(withSections, func(match string) string {
		sub := varTokenPattern.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		name := sub[1]
		val, exists := values[name]
		if !exists {
			return match
		}
		if !isHTML {
			if htmlVars[name] {
				return ""
			}
			return val
		}
		if htmlVars[name] {
			return val
		}
		return html.EscapeString(val)
	})
}

// expandSections evaluates {{#name}}...{{/name}} blocks without regex backreferences.
func expandSections(input string, values map[string]string) string {
	const maxIterations = 64
	out := input
	for range maxIterations {
		loc := openTagPattern.FindStringSubmatchIndex(out)
		if loc == nil {
			break
		}
		openStart, openEnd := loc[0], loc[1]
		name := out[loc[2]:loc[3]]
		closePattern := regexp.MustCompile(`\{\{/\s*` + regexp.QuoteMeta(name) + `\s*\}\}`)
		closeLoc := closePattern.FindStringIndex(out[openEnd:])
		if closeLoc == nil {
			break
		}
		closeStart := openEnd + closeLoc[0]
		closeEnd := openEnd + closeLoc[1]
		inner := out[openEnd:closeStart]
		val := strings.TrimSpace(values[name])
		replacement := ""
		if val != "" {
			replacement = inner
		}
		out = out[:openStart] + replacement + out[closeEnd:]
	}
	return out
}

func renderSubject(tmpl string, values map[string]string, htmlVars map[string]bool) string {
	filled := fillTemplate(tmpl, values, false, htmlVars)
	clean := strings.TrimSpace(lineBreakPattern.ReplaceAllString(filled, " "))
	runes := []rune(clean)
	if len(runes) > maxTemplateSubject {
		return string(runes[:maxTemplateSubject])
	}
	return clean
}

func renderByDefinition(
	def builtinTemplateDef,
	layoutHTML string,
	subjectTmpl string,
	bodyTmpl string,
	values map[string]string,
	brand brandSnapshot,
	siteURL string,
	target string,
) (renderedMail, error) {
	if def.IsLayout {
		return renderedMail{}, errors.New("公共邮件版式不能直接作为发送模板使用")
	}
	target = strings.ToUpper(strings.TrimSpace(target))
	if target == "" {
		target = renderTargetEmail
	}
	if target != renderTargetEmail && target != renderTargetPreview && target != renderTargetInbox {
		return renderedMail{}, errors.New("不支持的渲染目标：" + target)
	}
	merged := brandingVariables(brand, target == renderTargetPreview)
	if siteURL != "" && target != renderTargetInbox {
		merged["siteUrl"] = siteURL
	} else {
		merged["siteUrl"] = ""
	}
	for k, v := range values {
		merged[k] = v
	}
	if target == renderTargetInbox {
		merged["siteUrl"] = ""
	}
	htmlVars := htmlVariableSet(def)
	fullHTML := wrapWithLayout(layoutHTML, bodyTmpl)
	renderedHTML := fillTemplate(fullHTML, merged, true, htmlVars)
	renderedSub := renderSubject(subjectTmpl, merged, htmlVars)
	if renderedSub == "" {
		renderedSub = "系统通知"
	}
	var images []inlineImage
	if target == renderTargetEmail && strings.Contains(renderedHTML, "cid:"+logoContentID) && len(brand.Icon) > 0 {
		images = []inlineImage{{
			ContentID:   logoContentID,
			ContentType: brand.ContentType,
			Data:        brand.Icon,
		}}
	}
	return renderedMail{
		Subject:      renderedSub,
		HTML:         renderedHTML,
		PlainText:    htmlToPlainText(renderedHTML),
		InlineImages: images,
		Warnings:     inspectTemplateWarnings(def, subjectTmpl, bodyTmpl),
	}, nil
}

func validateRequiredVariables(def builtinTemplateDef, values map[string]string) error {
	var missing []string
	for _, v := range def.Variables {
		if !v.Required {
			continue
		}
		if strings.TrimSpace(values[v.Name]) == "" {
			missing = append(missing, fmt.Sprintf("%s(%s)", v.Label, v.Name))
		}
	}
	if len(missing) > 0 {
		return errors.New("缺少模板必填参数：" + strings.Join(missing, "、"))
	}
	return nil
}

// htmlToPlainText extracts readable text from rendered HTML for multipart/alternative plain text.
func htmlToPlainText(rawHTML string) string {
	doc, err := xhtml.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return strings.TrimSpace(rawHTML)
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			switch strings.ToLower(n.Data) {
			case "style", "script", "head", "title":
				return
			case "br":
				b.WriteByte('\n')
				return
			case "p", "div", "tr", "li", "h1", "h2", "h3", "h4", "blockquote", "hr":
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
			case "td", "th":
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
			}
		}
		if n.Type == xhtml.TextNode {
			text := multiSpacePattern.ReplaceAllString(strings.ReplaceAll(n.Data, "\r", ""), " ")
			b.WriteString(text)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == xhtml.ElementNode {
			switch strings.ToLower(n.Data) {
			case "p", "div", "tr", "li", "h1", "h2", "h3", "h4":
				b.WriteByte('\n')
			}
		}
	}
	walk(doc)
	lines := strings.Split(b.String(), "\n")
	cleaned := make([]string, 0, len(lines))
	blankRun := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			blankRun++
			if blankRun <= 1 && len(cleaned) > 0 {
				cleaned = append(cleaned, "")
			}
			continue
		}
		blankRun = 0
		cleaned = append(cleaned, t)
	}
	return strings.TrimSpace(strings.Join(cleaned, "\n"))
}

// sanitizeCustomHTML removes scriptable/dangerous HTML while preserving rich formatting for custom emails.
func sanitizeCustomHTML(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	allowedTags := map[string]bool{
		"p": true, "br": true, "strong": true, "b": true, "em": true, "i": true, "u": true, "s": true, "strike": true,
		"ul": true, "ol": true, "li": true, "blockquote": true, "pre": true, "code": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "hr": true, "a": true, "span": true, "div": true, "font": true,
		"table": true, "thead": true, "tbody": true, "tr": true, "th": true, "td": true, "img": true,
	}
	dropContentTags := map[string]bool{
		"script": true, "style": true, "iframe": true, "object": true, "embed": true, "form": true, "input": true, "button": true, "svg": true,
	}
	bodyCtx := &xhtml.Node{Type: xhtml.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := xhtml.ParseFragment(strings.NewReader(trimmed), bodyCtx)
	if err != nil {
		return "<p>" + strings.ReplaceAll(html.EscapeString(trimmed), "\n", "<br>") + "</p>"
	}
	var out bytes.Buffer
	var renderNode func(*xhtml.Node)
	renderNode = func(n *xhtml.Node) {
		switch n.Type {
		case xhtml.TextNode:
			out.WriteString(html.EscapeString(n.Data))
		case xhtml.ElementNode:
			tag := strings.ToLower(n.Data)
			if dropContentTags[tag] {
				return
			}
			if !allowedTags[tag] {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					renderNode(c)
				}
				return
			}
			emitTag := tag
			extraStyles := make([]string, 0, 2)
			if tag == "font" {
				emitTag = "span"
			}
			out.WriteByte('<')
			out.WriteString(emitTag)
			hasStyle := false
			for _, attr := range n.Attr {
				key := strings.ToLower(attr.Key)
				val := strings.TrimSpace(attr.Val)
				switch {
				case tag == "a" && key == "href":
					if isSafeURL(val, false) {
						out.WriteString(` href="` + html.EscapeString(val) + `" target="_blank" rel="noopener noreferrer"`)
					}
				case tag == "img" && key == "src":
					if isSafeURL(val, true) {
						out.WriteString(` src="` + html.EscapeString(val) + `"`)
						extraStyles = append(extraStyles, "max-width:100%", "height:auto", "border-radius:6px")
					}
				case tag == "img" && (key == "alt" || key == "width"):
					out.WriteString(` ` + key + `="` + html.EscapeString(val) + `"`)
				case tag == "font" && key == "color":
					if isSafeCSSColor(val) {
						extraStyles = append(extraStyles, "color:"+val)
					}
				case key == "style":
					if safeStyle := sanitizeInlineStyle(val); safeStyle != "" {
						extraStyles = append(extraStyles, safeStyle)
						hasStyle = true
					}
				case (tag == "td" || tag == "th") && (key == "colspan" || key == "rowspan" || key == "align"):
					out.WriteString(` ` + key + `="` + html.EscapeString(val) + `"`)
				}
			}
			if !hasStyle {
				switch emitTag {
				case "blockquote":
					extraStyles = append(extraStyles, "margin:12px 0", "padding:8px 14px", "border-left:3px solid #4682B4", "background-color:#f7f9fc", "color:#4a5a6a")
				case "a":
					extraStyles = append(extraStyles, "color:#2c5282", "text-decoration:underline")
				case "hr":
					extraStyles = append(extraStyles, "border:0", "border-top:1px solid #e3e9f0", "margin:16px 0")
				case "pre":
					extraStyles = append(extraStyles, "background-color:#f6f7fa", "padding:10px 12px", "border-radius:6px")
				case "h2":
					extraStyles = append(extraStyles, "font-size:18px", "margin:16px 0 8px", "color:#182433")
				case "h3":
					extraStyles = append(extraStyles, "font-size:15px", "margin:14px 0 6px", "color:#1f3b57")
				}
			}
			if len(extraStyles) > 0 {
				out.WriteString(` style="` + html.EscapeString(strings.Join(extraStyles, ";")) + `"`)
			}
			out.WriteByte('>')
			if emitTag == "br" || emitTag == "hr" || emitTag == "img" {
				return
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				renderNode(c)
			}
			out.WriteString("</" + emitTag + ">")
		}
	}
	for _, n := range nodes {
		renderNode(n)
	}
	return strings.TrimSpace(out.String())
}

var safeColorPattern = regexp.MustCompile(`^(#[0-9A-Fa-f]{3,6}|rgb\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}\s*\)|[A-Za-z]{3,20})$`)

func isSafeCSSColor(v string) bool {
	return safeColorPattern.MatchString(strings.TrimSpace(v))
}

func isSafeURL(raw string, allowDataImage bool) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if allowDataImage && strings.HasPrefix(lower, "data:image/") && !strings.HasPrefix(lower, "data:image/svg") {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return slices.Contains([]string{"http", "https", "mailto"}, strings.ToLower(u.Scheme))
}

func sanitizeInlineStyle(raw string) string {
	allowedProps := map[string]bool{
		"color": true, "background-color": true, "font-weight": true, "font-style": true,
		"text-decoration": true, "text-align": true, "font-size": true, "line-height": true,
		"margin": true, "margin-top": true, "margin-bottom": true, "padding": true, "padding-left": true,
		"border": true, "border-left": true, "border-top": true, "border-bottom": true, "border-radius": true,
		"max-width": true, "height": true, "display": true, "white-space": true,
	}
	parts := strings.Split(raw, ";")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		prop := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		lowerVal := strings.ToLower(val)
		if !allowedProps[prop] || val == "" || strings.Contains(lowerVal, "url(") ||
			strings.Contains(lowerVal, "expression(") || strings.Contains(lowerVal, "javascript:") {
			continue
		}
		kept = append(kept, prop+":"+val)
	}
	return strings.Join(kept, ";")
}

func plainTextToHTML(raw string) string {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n"), "\n\n")
	var b strings.Builder
	for _, para := range lines {
		p := strings.TrimSpace(para)
		if p == "" {
			continue
		}
		escaped := strings.ReplaceAll(html.EscapeString(p), "\n", "<br>")
		b.WriteString(`<p style="margin:0 0 12px;">`)
		b.WriteString(escaped)
		b.WriteString(`</p>`)
	}
	return b.String()
}
