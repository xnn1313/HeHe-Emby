// Package settings is the batch-3 scrape configuration registry: one
// schema table (key/type/default/range/group/apply-mode) driving
// validation, the admin settings API and the schema-rendered frontend
// form. Values live in the existing KV settings table; legacy keys
// (tmdb_api_key, scrape_workers, ...) keep their storage names so an
// upgrade loses nothing, new fields store under cfg_<snake_key>.
//
// Apply modes: "instant" fields are re-read by workers on every claim
// round; "restart" fields only take effect after a process restart
// (the boot snapshot lets the UI flag pending values). Fields whose
// subsystem does not exist yet carry Effective=false with a reason:
// they are stored and validated but rendered disabled — never fake
// switches.
package settings

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/store"
)

// Field types.
const (
	TypeBool   = "bool"
	TypeInt    = "int"
	TypeFloat  = "float"
	TypeString = "string"
	TypeEnum   = "enum"
	TypeList   = "list"   // ordered []string
	TypeSecret = "secret" // string, masked on read, empty submit keeps
)

// Apply modes.
const (
	ApplyInstant = "instant"
	ApplyRestart = "restart"
)

// Field is one schema registry entry.
type Field struct {
	Key     string   `json:"key"`
	Storage string   `json:"-"`
	Group   string   `json:"group"`
	Label   string   `json:"label"`
	Help    string   `json:"help,omitempty"`
	Type    string   `json:"type"`
	Default any      `json:"default"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
	Options []string `json:"options,omitempty"`
	Apply   string   `json:"apply"`
	// Effective=false marks a stored-but-not-wired field (grey in UI).
	Effective bool   `json:"effective"`
	Reason    string `json:"reason,omitempty"` // why not effective
}

func f64(v float64) *float64 { return &v }

// Group labels in render order.
var Groups = []struct{ Key, Label string }{
	{"language", "语言与标题"},
	{"concurrency", "并发与进程"},
	{"strm", "STRM 探测"},
	{"people", "人物"},
	{"mediainfo", "媒体信息文件"},
	{"tmdb", "TMDB"},
	{"image", "图片"},
	{"ratings", "评分"},
	{"douban", "豆瓣"},
	{"subtitle", "字幕"},
	{"screenshot", "截图"},
	{"refresh", "刷新与暂停"},
	{"markers", "片头片尾"},
	{"cover", "封面"},
}

func boolF(key, group, label string, def bool, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeBool, Default: def, Apply: ApplyInstant, Effective: true}
}
func intF(key, group, label string, def int, min, max float64, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeInt, Default: def, Min: f64(min), Max: f64(max), Apply: ApplyInstant, Effective: true}
}
func floatF(key, group, label string, def, min, max float64, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeFloat, Default: def, Min: f64(min), Max: f64(max), Apply: ApplyInstant, Effective: true}
}
func strF(key, group, label, def, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeString, Default: def, Apply: ApplyInstant, Effective: true}
}
func enumF(key, group, label, def string, opts []string, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeEnum, Default: def, Options: opts, Apply: ApplyInstant, Effective: true}
}
func secretF(key, group, label, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeSecret, Default: "", Apply: ApplyInstant, Effective: true}
}
func listF(key, group, label string, def []string, help string) Field {
	return Field{Key: key, Group: group, Label: label, Help: help, Type: TypeList, Default: def, Apply: ApplyInstant, Effective: true}
}

// grey marks a field stored+validated but not wired to any subsystem.
func grey(f Field, reason string) Field { f.Effective = false; f.Reason = reason; return f }

// restart marks a field that only applies after process restart.
func restart(f Field) Field { f.Apply = ApplyRestart; return f }

// legacy pins a field to its pre-batch-3 storage key.
func legacy(f Field, storage string) Field { f.Storage = storage; return f }

// Registry is the full batch-3 field table (Nova scrape settings
// field set + hehe existing settings folded in).
var Registry = []Field{
	// --- 语言与标题 ---
	legacy(strF("language", "language", "元数据语言", "zh-CN", "全局默认刮削语言；媒体库 options.metadataLanguage 优先。"), "tmdb_language"),
	strF("country", "language", "国家/地区", "CN", "全局默认地区（分级/上映）；媒体库 options.metadataCountry 优先。"),
	strF("imageLanguage", "language", "图片语言", "", "全局默认图片语言，空=跟随元数据语言，none=只要无字图；媒体库 options 优先。"),
	strF("titleLanguage", "language", "标题语言", "", "全局默认标题语言，空=跟随元数据语言；媒体库 options.titleLanguage 优先。"),
	listF("titleLanguages", "language", "标题语言顺序", []string{}, "标题语言与元数据语言不同时，按此顺序依次尝试取标题（逗号分隔，如 zh-CN, en-US）；为空只用标题语言。"),
	grey(boolF("aniListRankEnabled", "language", "AniList 排名", false, ""), "未生效：无 AniList 数据源"),
	grey(boolF("multiKeyEnabled", "language", "多密钥轮换", false, ""), "未生效：TMDB 只支持单密钥"),
	boolF("includeAdult", "language", "包含成人内容", false, "TMDB 搜索时传 include_adult。"),
	intF("maxCast", "language", "演职员上限", 20, 0, 200, "每条目最多保留的演员数，0=不限（批 3 前固定 20）。"),
	legacy(floatF("matchThreshold", "language", "匹配置信度阈值", 0.6, 0.05, 1, "低于此分数不自动应用，进待识别。"), "scrape_match_threshold"),

	// --- 并发与进程 ---
	legacy(intF("scrapeConcurrency", "concurrency", "刮削并发", 4, 1, 64, "刮削 worker 同时处理条目数，运行中改动下一轮领取即生效。"), "scrape_workers"),
	restart(grey(intF("scrapeCpuCores", "concurrency", "刮削 CPU 核数", 0, 0, 128, ""), "未生效：未做 CPU 亲和/限核")),
	intF("probeConcurrency", "concurrency", "探测并发", 4, 1, 64, "ffprobe 探测同时处理文件数。"),
	intF("probeTimeoutSec", "concurrency", "探测超时（秒）", 30, 5, 300, "单个文件 ffprobe 超时。"),
	intF("probeHistoryDays", "concurrency", "探测失败保留天数", 30, 1, 365, "探测失败记录超过此天数自动清理。"),
	restart(grey(intF("processCores", "concurrency", "进程核数", 0, 0, 128, ""), "未生效：未做 CPU 亲和/限核")),
	restart(grey(strF("processCpuList", "concurrency", "进程 CPU 列表", "", ""), "未生效：未做 CPU 亲和/限核")),
	restart(grey(intF("processNice", "concurrency", "进程 nice 值", 0, -20, 19, ""), "未生效：未调整进程优先级")),
	restart(grey(strF("allowedCpus", "concurrency", "允许的 CPU", "", ""), "未生效：未做 CPU 亲和/限核")),
	intF("ffmpegConcurrency", "concurrency", "ffmpeg 并发", 2, 1, 16, "截图与片头片尾指纹的 ffmpeg 同时运行上限。"),
	restart(grey(enumF("hwAccel", "concurrency", "硬件加速", "none", []string{"none", "vaapi", "nvenc", "qsv", "videotoolbox"}, ""), "未生效：无转码管线，截图/指纹走 CPU")),
	restart(grey(strF("hwDevice", "concurrency", "硬件设备", "", ""), "未生效：无转码管线")),
	legacy(boolF("ffprobeEnabled", "concurrency", "启用 ffprobe 探测", true, "关闭后不探测媒体信息（已有 mediainfo 不受影响）。"), "ffprobe_enabled"),

	// --- STRM 探测 ---
	boolF("strmProbe", "strm", "探测 STRM 目标", true, "对 .strm 指向的 URL 做 ffprobe 补媒体信息（此前 STRM 不探测）。"),
	intF("strmProbeConcurrency", "strm", "STRM 探测并发", 4, 1, 64, ""),
	intF("strmProbeIntervalMs", "strm", "STRM 探测间隔（毫秒）", 0, 0, 60000, "相邻两次 STRM 探测启动的最小间隔。"),
	intF("strmProbeRetries", "strm", "STRM 探测重试", 2, 0, 5, "单个 STRM 探测失败后的重试次数。"),
	intF("strmProbeBreakerThreshold", "strm", "熔断连续失败阈值", 10, 1, 1000, "连续失败达到此数后熔断，暂停 STRM 探测。"),
	intF("strmProbeBreakerCooldownMin", "strm", "熔断冷却（分钟）", 30, 1, 1440, "冷却结束后放行 1 个试探（half-open），成功恢复、失败再冷却。"),

	// --- 人物 ---
	boolF("hidePeopleWithoutImage", "people", "隐藏无头像人物", false, "条目详情与人物列表不显示没有头像的人物。"),
	boolF("hidePeopleInSearch", "people", "搜索中隐藏人物", false, "搜索提示不返回人物。"),
	boolF("peopleOnline", "people", "联网补人物详情", true, "刮削时联网取人物外部 ID/生卒/出生地；关闭只用演职员表信息。"),
	boolF("peopleAuto", "people", "自动下载人物头像", true, "刮削时自动下载人物头像；关闭不下载（已有头像保留）。"),
	strF("embyPeopleDir", "people", "人物头像目录", "", "空=配置目录 metadata/people；填了则头像下载到此目录。"),

	// --- 媒体信息文件 ---
	boolF("mediaInfoRead", "mediainfo", "读取 mediainfo 边车", true, "扫描时读取同目录 -mediainfo.json；关闭则忽略边车、只认 ffprobe 结果。"),
	enumF("mediaInfoExport", "mediainfo", "导出 mediainfo", "none", []string{"none", "media", "config"}, "探测后导出 mediainfo JSON（仅内嵌流）：media=媒体同目录 -mediainfo.json（只读库不写），config=配置目录。"),
	boolF("syncMediaInfo", "mediainfo", "同步 mediainfo", false, "探测/刮削后把 mediainfo 同步导出（需先选导出位置，none 时不可开）。"),
	boolF("syncMediaInfoOverwrite", "mediainfo", "同步时覆盖已有", false, "导出时覆盖已存在的 mediainfo 文件；关闭则已有文件不覆盖。"),
	grey(boolF("syncMediaInfoMarkers", "mediainfo", "同步片头片尾到 mediainfo", false, ""), "未生效：mediainfo 导出不含 markers 段"),
	boolF("syncMediaInfoExport", "mediainfo", "探测后自动导出", false, "每次探测成功后自动导出（等同 syncMediaInfo 的探测侧开关）。"),
	grey(boolF("syncMediaInfoAssistant", "mediainfo", "mediainfo 助手同步", false, ""), "未生效：无外部助手协议"),
	grey(boolF("syncMediaInfoRestoreOnly", "mediainfo", "仅恢复模式", false, ""), "未生效：无 mediainfo 恢复流程"),

	// --- TMDB ---
	legacy(secretF("tmdbApiKey", "tmdb", "TMDB API Key", "v3 密钥或 v4 令牌，只存服务器、页面只回尾 4 位。"), "tmdb_api_key"),
	legacy(strF("tmdbApiUrl", "tmdb", "TMDB API 地址", "", "空=官方 https://api.themoviedb.org/3，可填反代。"), "tmdb_base_url"),
	legacy(strF("tmdbImageUrl", "tmdb", "TMDB 图片地址", "", "空=官方 https://image.tmdb.org/t/p，可填反代。"), "tmdb_image_base"),
	intF("tmdbRateLimit", "tmdb", "TMDB 限速（次/10 秒）", 40, 1, 1000, "TMDB API 请求速率上限，40 ≈ 每请求间隔 250ms（批 3 前固定值）。"),
	secretF("httpProxy", "tmdb", "HTTP 代理", "全局代理（TMDB/图片/评分外呼共用），如 http://127.0.0.1:7890；含凭据时页面只回尾 4 位。"),

	// --- 图片 ---
	enumF("imageMode", "image", "图片模式", "download", []string{"download", "link"}, "download=下载到本地；link=只存远程 URL，客户端看图时跳转（不占本地空间，依赖外网）。"),
	enumF("imageSize", "image", "图片尺寸", "original", []string{"original", "w1280", "w780", "w500", "w342"}, "海报/背景下载尺寸；original=原图（批 3 前海报 w780、背景 w1280）。"),
	intF("maxBackdrops", "image", "最多背景图", 1, 0, 20, "每条目最多保留的背景图数，0=不下载背景。"),
	boolF("downloadThumb", "image", "下载剧集缩略图", true, "下载单集 still 图；关闭则单集无图（截图开关另控）。"),
	intF("imageConcurrency", "image", "图片下载并发", 4, 1, 32, "单条目内图片并行下载上限。"),
	enumF("metadataSave", "image", "元数据图片保存位置", "config", []string{"media", "config"}, "config=配置目录（现状）；media=媒体同目录 poster.jpg/backdrop.jpg（只读库仍存配置目录）。"),

	// --- 评分 ---
	legacy(secretF("mdblistApiKey", "ratings", "MDBList API Key", ""), "mdblist_api_key"),
	intF("mdblistDailyLimit", "ratings", "MDBList 每日上限", 0, 0, 100000, "0=不限；达到后当天不再调用 MDBList。"),
	intF("ratingsRefreshDays", "ratings", "评分刷新间隔（天）", 7, 0, 365, "评分批量刷新时跳过此天数内已刷新的条目，0=每次都刷。"),
	enumF("communityRatingSource", "ratings", "社区评分来源", "tmdb", []string{"tmdb", "mdblist", "douban"}, "条目主评分（CommunityRating）取哪个源；该源无分时回退 TMDB。"),

	// --- 豆瓣（无 cookie 字段）---
	// 默认开：保批 3 前行为（douban_enabled 未设=开）；小八表建议默认关，
	// 但改默认会静默停掉现有用户的豆瓣评分，故保留开并在 UI 明示。
	legacy(boolF("doubanEnabled", "douban", "启用豆瓣评分", true, "按片名+年份搜豆瓣评分。无 cookie 字段。"), "douban_enabled"),
	enumF("doubanProxyMode", "douban", "豆瓣代理模式", "none", []string{"none", "custom", "global"}, "none=直连，custom=用下方豆瓣代理，global=用全局 HTTP 代理。"),
	secretF("doubanProxy", "douban", "豆瓣代理", "代理模式为 custom 时使用。"),
	strF("doubanApiUrl", "douban", "豆瓣接口地址", "", "空=官方 https://movie.douban.com。"),
	intF("doubanRatePerMin", "douban", "豆瓣速率（次/窗口）", 20, 1, 600, "豆瓣请求速率上限。"),
	intF("doubanWindow", "douban", "豆瓣速率窗口（分钟）", 1, 1, 60, "与速率配合：每窗口最多请求次数。"),
	intF("doubanRefreshDays", "douban", "豆瓣刷新间隔（天）", 7, 0, 365, "豆瓣评分刷新最小间隔（与评分刷新间隔取大）。"),
	intF("doubanStableRefreshDays", "douban", "豆瓣稳定期刷新（天）", 30, 0, 730, "已有豆瓣分的条目按此更长间隔刷新。"),
	grey(boolF("doubanFillChinese", "douban", "豆瓣补中文信息", false, ""), "未生效：豆瓣源只取评分，不补标题/简介"),
	grey(strF("doubanCacheDir", "douban", "豆瓣缓存目录", "", ""), "未生效：豆瓣结果直接落库，无文件缓存"),
	grey(strF("doubanImdbMapFile", "douban", "豆瓣 IMDb 映射文件", "", ""), "未生效：无 IMDb→豆瓣映射表导入"),

	// --- 字幕 ---
	grey(secretF("assrtToken", "subtitle", "ASSRT Token", ""), "未生效：ASSRT 字幕源未实现"),
	grey(boolF("subtitleEmbyApi", "subtitle", "字幕走 Emby API", false, ""), "未生效：字幕只认本地外挂文件"),

	// --- 截图 ---
	boolF("screenshotEpisodes", "screenshot", "单集截图兜底", true, "单集无 TMDB still 时用 ffmpeg 截图。"),
	boolF("screenshotMovies", "screenshot", "电影截图兜底", false, "电影无海报时用 ffmpeg 截图当海报。"),
	intF("screenshotPercent", "screenshot", "截图位置（%）", 10, 10, 90, "按时长百分比取帧（与秒数二选一，秒数>0 时用秒数）。"),
	intF("screenshotSeconds", "screenshot", "截图位置（秒）", 0, 0, 7200, "0=按百分比。"),
	boolF("screenshotStrm", "screenshot", "允许 STRM 截图", false, "对 STRM 目标 URL 截图（走网络拉流）。"),
	boolF("screenshotReplaceWithTmdb", "screenshot", "优先 TMDB 图", true, "开=有 TMDB still 就用它、截图兜底（现状）；关=先截图。"),
	intF("screenshotMaxWidth", "screenshot", "截图最大宽度", 1280, 160, 3840, "截图缩放上限宽度。"),

	// --- 刷新与暂停 ---
	enumF("embyRefreshScan", "refresh", "刷新后扫描模式", "none", []string{"quick", "full", "none"}, "计划扫描后自动刮削模式：quick=只刮到期条目，full=全量重刮，none=不自动刮。媒体库 options.refreshScan 设 quick/full 时优先于全局；全局开启后单库设 none 不豁免。"),
	boolF("scrapePaused", "refresh", "暂停刮削", false, "停领取新刮削任务，进行中的跑完；手动单条刮削不受影响。"),
	boolF("pauseProbe", "refresh", "暂停探测", false, "停领取新探测任务（含 STRM），进行中的跑完。"),
	boolF("pauseMarkers", "refresh", "暂停片头片尾", false, "停自动片头片尾检测；手动检测不受影响。"),
	boolF("pauseJobs", "refresh", "暂停计划任务", false, "计划任务到点不启动；手动立即运行不受影响。"),
	boolF("pauseToolRefresh", "refresh", "暂停工具刷新", false, "停评分批量刷新与封面批量生成等工具类刷新。"),

	// --- 片头片尾 ---
	boolF("markersEnabled", "markers", "启用片头片尾", true, "全局开关；媒体库 options.markersEnabled 仍逐库控制。"),
	grey(boolF("markersKeepOutput", "markers", "保留检测输出", false, ""), "未生效：指纹检测无中间输出文件"),
	grey(boolF("markersFromFile", "markers", "从文件读 markers", false, ""), "未生效：无 markers 边车文件格式"),
	boolF("markersFromChapters", "markers", "从章节识别", false, "探测后按章节名（intro/opening/credits/ending 等）生成片头片尾。"),
	grey(boolF("markerOnline", "markers", "在线 markers", false, ""), "未生效：在线 markers 源未实现"),
	grey(boolF("markerTheIntroDb", "markers", "TheIntroDB", false, ""), "未生效：TheIntroDB 已搁置（命中率低）"),
	grey(secretF("theintrodbApiKey", "markers", "TheIntroDB Key", ""), "未生效：TheIntroDB 已搁置"),
	grey(listF("markerOnlinePriority", "markers", "在线源顺序", []string{}, ""), "未生效：在线 markers 源未实现"),
	grey(floatF("theintrodbMinConfidence", "markers", "TheIntroDB 最低置信度", 0.5, 0, 1, ""), "未生效：TheIntroDB 已搁置"),
	grey(boolF("theintrodbSubmitEnabled", "markers", "提交到 TheIntroDB", false, ""), "未生效：TheIntroDB 已搁置"),
	boolF("markerExport", "markers", "导出 markers 到 NFO", false, "写 NFO 时带上片头片尾（normal 库）。"),
	grey(boolF("markerExportExternal", "markers", "导出外部 markers 文件", false, ""), "未生效：无外部 markers 文件格式"),
	boolF("markerDetectCredits", "markers", "检测片尾", true, "指纹检测是否同时找片尾。"),
	boolF("markerDetectStrm", "markers", "允许 STRM 检测", false, "指纹检测包含 STRM 目标（走网络拉流）。"),
	intF("markerIntroMinSec", "markers", "片头最短（秒）", 5, 1, 600, "短于此的共同片段不算片头。"),
	intF("markerIntroMaxSec", "markers", "片头最长（秒）", 300, 10, 1800, "长于此的共同片段不算片头。"),
	intF("markerIntroScanPercent", "markers", "片头扫描范围（%）", 50, 1, 100, "在每集前百分之多少时长内找片头（与秒数上限取小）。"),
	intF("markerIntroScanMaxSec", "markers", "片头扫描上限（秒）", 600, 30, 3600, ""),
	intF("markerCreditsScanPercent", "markers", "片尾扫描范围（%）", 25, 1, 100, "在每集后百分之多少时长内找片尾（与秒数上限取小）。"),
	intF("markerCreditsScanMaxSec", "markers", "片尾扫描上限（秒）", 360, 30, 3600, ""),

	// --- 封面（现有设置迁入）---
	legacy(strF("coverFontUrl", "cover", "封面字体地址", "", "TTF 下载地址，封面文字用；空=不下载。"), "cover_font_url"),
}

var byKey = func() map[string]*Field {
	m := map[string]*Field{}
	for i := range Registry {
		f := &Registry[i]
		if f.Storage == "" {
			f.Storage = "cfg_" + snake(f.Key)
		}
		m[f.Key] = f
	}
	return m
}()

var camelRe = regexp.MustCompile(`([a-z0-9])([A-Z])`)

func snake(s string) string {
	return strings.ToLower(camelRe.ReplaceAllString(s, "${1}_${2}"))
}

// Lookup returns the schema field for a key.
func Lookup(key string) (*Field, bool) {
	f, ok := byKey[key]
	return f, ok
}

// raw reads the stored string for a field ("" = unset).
func raw(h *store.Holder, f *Field) string {
	v, _ := h.Get().GetSetting(f.Storage)
	return v
}

// Value returns the effective typed value: stored value parsed, or the
// schema default when unset/unparseable.
func Value(h *store.Holder, key string) any {
	f, ok := byKey[key]
	if !ok {
		return nil
	}
	s := raw(h, f)
	if s == "" {
		return cloneDefault(f)
	}
	v, err := parseStored(f, s)
	if err != nil {
		return cloneDefault(f)
	}
	return v
}

func cloneDefault(f *Field) any {
	if f.Type == TypeList {
		if l, ok := f.Default.([]string); ok {
			return append([]string{}, l...)
		}
		return []string{}
	}
	return f.Default
}

// parseStored converts the KV string form to the typed value.
func parseStored(f *Field, s string) (any, error) {
	switch f.Type {
	case TypeBool:
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "1", "true":
			return true, nil
		case "0", "false":
			return false, nil
		}
		return nil, fmt.Errorf("bad bool %q", s)
	case TypeInt:
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			// Legacy float-ish ints ("4.0") tolerate.
			fl, ferr := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if ferr != nil {
				return nil, err
			}
			n = int(fl)
		}
		return n, nil
	case TypeFloat:
		return strconv.ParseFloat(strings.TrimSpace(s), 64)
	case TypeList:
		var out []string
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			// Tolerate comma-separated legacy/manual values.
			out = []string{}
			for _, p := range strings.Split(s, ",") {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
		}
		if out == nil {
			out = []string{}
		}
		return out, nil
	default: // string/enum/secret
		return s, nil
	}
}

// encodeStored converts a typed value to the KV string form.
func encodeStored(f *Field, v any) string {
	switch f.Type {
	case TypeBool:
		if v.(bool) {
			return "1"
		}
		return "0"
	case TypeInt:
		return strconv.Itoa(v.(int))
	case TypeFloat:
		return strconv.FormatFloat(v.(float64), 'f', -1, 64)
	case TypeList:
		b, _ := json.Marshal(v.([]string))
		return string(b)
	default:
		return v.(string)
	}
}

// Typed getters (schema defaults applied).
func Bool(h *store.Holder, key string) bool {
	v, _ := Value(h, key).(bool)
	return v
}
func Int(h *store.Holder, key string) int {
	v, _ := Value(h, key).(int)
	return v
}
func Float(h *store.Holder, key string) float64 {
	v, _ := Value(h, key).(float64)
	return v
}
func Str(h *store.Holder, key string) string {
	v, _ := Value(h, key).(string)
	return v
}
func List(h *store.Holder, key string) []string {
	v, _ := Value(h, key).([]string)
	if v == nil {
		return []string{}
	}
	return v
}

// Paused reports one of the five pause switches.
func Paused(h *store.Holder, key string) bool { return Bool(h, key) }

// PauseState is the five pause switches for status payloads.
func PauseState(h *store.Holder) map[string]bool {
	return map[string]bool{
		"scrapePaused":     Bool(h, "scrapePaused"),
		"pauseProbe":       Bool(h, "pauseProbe"),
		"pauseMarkers":     Bool(h, "pauseMarkers"),
		"pauseJobs":        Bool(h, "pauseJobs"),
		"pauseToolRefresh": Bool(h, "pauseToolRefresh"),
	}
}

// --- boot snapshot (restart-apply fields) ---

var (
	bootMu       sync.Mutex
	bootSnapshot map[string]any
)

// SnapshotBoot records restart-field values at process start. Call
// once from main after the store opens; the settings API lazily
// snapshots on first read when main did not (tests).
func SnapshotBoot(h *store.Holder) {
	bootMu.Lock()
	defer bootMu.Unlock()
	bootSnapshot = map[string]any{}
	for i := range Registry {
		f := &Registry[i]
		if f.Apply == ApplyRestart {
			bootSnapshot[f.Key] = Value(h, f.Key)
		}
	}
}

func bootValue(h *store.Holder, key string) any {
	bootMu.Lock()
	if bootSnapshot == nil {
		bootMu.Unlock()
		SnapshotBoot(h)
		bootMu.Lock()
	}
	defer bootMu.Unlock()
	return bootSnapshot[key]
}

// --- validation / update ---

var (
	languageRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
	countryRe  = regexp.MustCompile(`^[A-Za-z]{2}$`)
)

// FieldError names the offending field of a rejected update.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"error"`
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

// validateValue checks one incoming JSON value against its field and
// returns the typed value. Secret empty string means "keep existing"
// and returns (nil, nil).
func validateValue(f *Field, raw json.RawMessage) (any, error) {
	switch f.Type {
	case TypeBool:
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("must be a boolean")
		}
		return v, nil
	case TypeInt:
		var v float64
		if err := json.Unmarshal(raw, &v); err != nil || v != math.Trunc(v) {
			return nil, fmt.Errorf("must be an integer")
		}
		if err := checkRange(f, v); err != nil {
			return nil, err
		}
		return int(v), nil
	case TypeFloat:
		var v float64
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("must be a number")
		}
		if err := checkRange(f, v); err != nil {
			return nil, err
		}
		return v, nil
	case TypeList:
		var v []string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("must be an array of strings")
		}
		out := []string{}
		for _, s := range v {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if len(s) > 128 {
				return nil, fmt.Errorf("entry too long")
			}
			out = append(out, s)
		}
		if len(out) > 32 {
			return nil, fmt.Errorf("at most 32 entries")
		}
		if f.Key == "titleLanguages" {
			for _, s := range out {
				if !languageRe.MatchString(s) {
					return nil, fmt.Errorf("invalid language code %q", s)
				}
			}
		}
		return out, nil
	default: // string / enum / secret
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("must be a string")
		}
		v = strings.TrimSpace(v)
		if f.Type == TypeSecret && v == "" {
			return nil, nil // keep existing
		}
		if len(v) > 2048 {
			return nil, fmt.Errorf("too long")
		}
		if f.Type == TypeEnum {
			ok := false
			for _, o := range f.Options {
				if v == o {
					ok = true
					break
				}
			}
			if !ok {
				return nil, fmt.Errorf("must be one of %s", strings.Join(f.Options, "|"))
			}
		}
		if err := validateStringField(f, v); err != nil {
			return nil, err
		}
		return v, nil
	}
}

func checkRange(f *Field, v float64) error {
	if f.Min != nil && v < *f.Min {
		return fmt.Errorf("must be >= %v", trimNum(*f.Min))
	}
	if f.Max != nil && v > *f.Max {
		return fmt.Errorf("must be <= %v", trimNum(*f.Max))
	}
	return nil
}

func trimNum(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func validateStringField(f *Field, v string) error {
	switch f.Key {
	case "language", "titleLanguage":
		if v != "" && !languageRe.MatchString(v) {
			return fmt.Errorf("invalid language code %q", v)
		}
	case "imageLanguage":
		if v != "" && v != "none" && !languageRe.MatchString(v) {
			return fmt.Errorf("must be empty, none, or a language code")
		}
	case "country":
		if v != "" && !countryRe.MatchString(v) {
			return fmt.Errorf("must be a 2-letter country code")
		}
	case "tmdbApiUrl", "tmdbImageUrl", "doubanApiUrl", "coverFontUrl":
		if v != "" {
			u, err := url.Parse(v)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("must be an http(s) URL")
			}
		}
	case "httpProxy", "doubanProxy":
		if v != "" {
			u, err := url.Parse(v)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
				return fmt.Errorf("must be a proxy URL like http://host:port")
			}
		}
	}
	return nil
}

// crossCheck validates relationships on the merged (current + update)
// state. Returns a FieldError naming the field to fix.
func crossCheck(merged map[string]any) error {
	get := func(k string) any { return merged[k] }
	if get("mediaInfoExport") == "none" {
		for _, k := range []string{"syncMediaInfo", "syncMediaInfoExport"} {
			if b, _ := get(k).(bool); b {
				return &FieldError{k, "mediaInfoExport=none 时不可开启，先选导出位置"}
			}
		}
	}
	if lo, hi := get("markerIntroMinSec").(int), get("markerIntroMaxSec").(int); lo >= hi {
		return &FieldError{"markerIntroMinSec", "must be < markerIntroMaxSec"}
	}
	return nil
}

// Update applies a partial settings update atomically from the
// caller's perspective: every field is validated first; any illegal
// field rejects the whole update naming that field, nothing is
// written. Secret fields submitted empty (or as the masked tail)
// keep their stored value.
func Update(h *store.Holder, patch map[string]json.RawMessage) error {
	typed := map[string]any{}
	keys := make([]string, 0, len(patch))
	for k := range patch {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic first-error field
	for _, k := range keys {
		f, ok := byKey[k]
		if !ok {
			return &FieldError{k, "unknown setting"}
		}
		v, err := validateValue(f, patch[k])
		if err != nil {
			return &FieldError{k, err.Error()}
		}
		if v == nil {
			continue // secret keep-existing
		}
		if f.Type == TypeSecret {
			// Masked placeholder round-trip also means keep.
			if s, _ := v.(string); strings.HasPrefix(s, "••••") {
				continue
			}
		}
		typed[k] = v
	}
	// Cross-field check on merged state.
	merged := map[string]any{}
	for i := range Registry {
		merged[Registry[i].Key] = Value(h, Registry[i].Key)
	}
	for k, v := range typed {
		merged[k] = v
	}
	if err := crossCheck(merged); err != nil {
		return err
	}
	st := h.Get()
	for k, v := range typed {
		if err := st.SetSetting(byKey[k].Storage, encodeStored(byKey[k], v)); err != nil {
			return err
		}
	}
	return nil
}

// MaskSecret renders a secret for display: only the last 4 chars.
func MaskSecret(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 4 {
		return "••••"
	}
	return "••••" + v[len(v)-4:]
}

// FieldView is one field plus its current value for the settings API.
type FieldView struct {
	Field
	Value          any  `json:"value"`
	Set            bool `json:"set,omitempty"`            // secret: a value is stored
	PendingRestart bool `json:"pendingRestart,omitempty"` // restart field differs from boot
}

// View returns every field with its current (masked for secrets)
// value, in registry order.
func View(h *store.Holder) []FieldView {
	out := make([]FieldView, 0, len(Registry))
	for i := range Registry {
		f := Registry[i]
		fv := FieldView{Field: f}
		if f.Type == TypeSecret {
			s := Str(h, f.Key)
			fv.Value = MaskSecret(s)
			fv.Set = s != ""
		} else {
			fv.Value = Value(h, f.Key)
		}
		if f.Apply == ApplyRestart {
			fv.PendingRestart = fmt.Sprint(Value(h, f.Key)) != fmt.Sprint(bootValue(h, f.Key))
		}
		out = append(out, fv)
	}
	return out
}

// --- usage counting (provider + day) ---

// DayKey is the usage bucket for a moment (local date).
func DayKey(t time.Time) string { return t.Format("2006-01-02") }

// RecordUsage increments today's counter for a provider
// (tmdb/mdblist/douban/image/...). Best-effort: counting must never
// break the call it measures.
func RecordUsage(h *store.Holder, provider string) {
	day := DayKey(time.Now())
	h.Get().DB.Exec(`INSERT INTO usage_counts(provider, day, count) VALUES (?, ?, 1)
		ON CONFLICT(provider, day) DO UPDATE SET count = usage_counts.count + 1`, provider, day)
}

// UsageToday returns today's count for one provider (0 when none).
func UsageToday(h *store.Holder, provider string) int {
	var n int
	h.Get().DB.QueryRow(`SELECT count FROM usage_counts WHERE provider = ? AND day = ?`,
		provider, DayKey(time.Now())).Scan(&n)
	return n
}

// UsageRow is one provider/day counter.
type UsageRow struct {
	Provider string `json:"provider"`
	Day      string `json:"day"`
	Count    int    `json:"count"`
}

// UsageRecent returns counters for the last `days` days (today
// included), newest day first. Cross-day reset is inherent: each day
// is its own row.
func UsageRecent(h *store.Holder, days int) []UsageRow {
	if days <= 0 {
		days = 7
	}
	since := DayKey(time.Now().AddDate(0, 0, -(days - 1)))
	rows, err := h.Get().DB.Query(`SELECT provider, day, count FROM usage_counts
		WHERE day >= ? ORDER BY day DESC, provider`, since)
	if err != nil {
		return []UsageRow{}
	}
	defer rows.Close()
	out := []UsageRow{}
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Provider, &r.Day, &r.Count); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// --- shared HTTP client (global proxy) ---

// HTTPClient builds a client honoring the global httpProxy setting
// (or an explicit override when non-empty).
func HTTPClient(h *store.Holder, timeout time.Duration, proxyOverride string) *http.Client {
	proxy := proxyOverride
	if proxy == "" && h != nil {
		proxy = Str(h, "httpProxy")
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil && u.Host != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// --- ffmpeg concurrency gate ---

var (
	ffmpegMu       sync.Mutex
	ffmpegCond     = sync.NewCond(&ffmpegMu)
	ffmpegInFlight int
)

// FFmpegAcquire blocks until fewer than ffmpegConcurrency ffmpeg
// processes are running; the returned func releases the slot. The
// limit is re-read on every wakeup, so raising it takes effect
// immediately for waiters.
func FFmpegAcquire(h *store.Holder) func() {
	ffmpegMu.Lock()
	for {
		limit := Int(h, "ffmpegConcurrency")
		if limit < 1 {
			limit = 1
		}
		if ffmpegInFlight < limit {
			break
		}
		ffmpegCond.Wait()
	}
	ffmpegInFlight++
	ffmpegMu.Unlock()
	return func() {
		ffmpegMu.Lock()
		ffmpegInFlight--
		ffmpegCond.Broadcast()
		ffmpegMu.Unlock()
	}
}
