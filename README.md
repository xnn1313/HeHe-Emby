# nova-server

独立 Emby 兼容媒体服务器（Nova 式）：自己管媒体库、刮削与播放，不依赖上游 Emby。
业务优先，授权延后。Clean-room 功能级实现，参考 NovaEmby 功能面，不复制其代码。

## 状态

- 路线图：见目标文档 `ROADMAP.md`（M0 骨架 → M1 媒体库 → M2 播放 → M3 刮削 → M4 管理 → M5 增值）
- 当前：M1 媒体库完成（2026-12-01）：建库（电影/剧集/混合、正常/只读）、增量扫描、只读 NFO+图片+`-mediainfo.json`、删除保护、多版本、浏览/搜索/筛选 API、图片缩小+磁盘缓存（JPEG，WebP 待补）、扫库通知（Emby 格式兼容）+路径映射+延时合并、目录选择器、网页海报墙。`go test ./...` 全绿；本 VM 真跑样本库验证（只读不改媒体目录）；109 Docker 镜像 `nova-server:m1`（30.6 MB）构建并跑通。M0 见下条。下一步 M2 播放。
- M1.1 补完（2026-12-01，应用户要求把 M0/M1 欠账清零）：有损 WebP（libwebp，浏览器 Accept 自动走 WebP，无库时回退 JPEG；WebP 源图也能缩放）、图片缓存上限清理、日志落盘+轮转（10MB×3）+下载接口、限速分类接线（login/browse/image/api）、库编辑 API+网页编辑/排序/目录选择器、扫库通知目录级扫描、`config.example.json`。`go test ./...` 全绿；109 镜像 `nova-server:m1.1`（36.3 MB，含 libwebp）容器内 WebP 验证通过。仍未做：PostgreSQL 实现（M0 定义即只留接口，等用户拍板外部 DSN 还是内置）。
- 内置 PostgreSQL（2026-12-01，用户拍板学 Nova 内置）：初始化时可选 SQLite / 内置 PG / 外部 PG（填 DSN）。内置模式由主程序拉起 PostgreSQL 子进程（initdb 首次建库、数据在 `<config>/pgdata`、密码随机生成存 `<config>/pg_password.txt`、只听 127.0.0.1、root 运行时降权到 postgres 用户、退出时优雅停机、重启自动拉起）；Docker 镜像含 PostgreSQL 17。`go test ./...` 全绿（含 PG 存储测试）；本 VM 与 109 容器（`nova-server:m2pg`，90.4 MB）均验证：选内置 PG 建管理员→扫库→重启数据还在。
- M2 播放（2026-12-01）：Emby 兼容 API 子集（AuthenticateByName 登录、Views/Items/详情/图片、PlaybackInfo 多版本、直放 Range 拖动、.strm 跳转 302、本地 strm 目标直放、外挂字幕、播放进度/续播/看完 90% 自动标已看、标记已看/收藏、深度删除连文件一起删），网页详情页可直接播放并上报进度。`go test ./...` 全绿（含模拟 Emby 客户端全流程测试）；109 镜像 `nova-server:m2`（90.5 MB）验证通过。真实 Emby 客户端（Infuse 等）未实测，需用户真机连一次验收。
- M3 刮削（2026-12-01）：TMDB 在线刮削（管理员设置里填 API Key 和语言；电影/剧集按名+年匹配，已有 TMDB ID 的直接拉详情；季海报、集名/简介/播出日期、演员导演和头像、评分、类型/出品方；图片下载到 `<config>/metadata`，不写媒体目录，只读模式也安全）+ ffprobe 补媒体信息（时长/码率，刮削时自动或单独跑）。网页有刮削设置、库级刮削/ffprobe 按钮、单条重新刮削。`go test ./...` 全绿（含假 TMDB 全流程测试）；109 镜像 `nova-server:m3`（263 MB，含 ffmpeg）验证通过。真实 TMDB 未实测（需用户自己的 Key）。
- M3.1 欠账清零（2026-12-01）：修「重扫冲掉刮削结果」（扫描写入按来源分级：锁定 > NFO > 在线 > 文件名，带回归测试）；条目可锁定元数据（扫描/刮削都不动）；正常模式刮削后 NFO 写回媒体目录（Emby 命名，换回 Emby 能读）；按库设刮削语言；优先无文字海报；集剧照（TMDB still，无则 ffmpeg 截图）；未匹配可手动识别（搜候选点选）；人物合并/隐藏；TMDB 反代地址设置页入口；ISO 跳过探测、蓝光 BDMV 目录识别；章节（ffprobe）+ 片头/片尾标记与跳过；字幕上传/删除管理。`go test ./...` 全绿；109 镜像 `nova-server:m3.1`（264 MB）验证通过。
- M4 管理后台（2026-12-01）：用户增删改/批量启停改权删/JSON 导入（先预览）/最后管理员保护；设备会话列表+踢下线；每用户同时播放上限（超限 403）；计划任务（扫库/刮削/ffprobe/备份/数据库优化/缓存清理，间隔调度+运行历史+立即跑，扫库后自动刮削开关）；备份还原（在线快照 zip：SQLite VACUUM INTO / PG pg_dump，含配置可选刮削图，保留份数，上传校验，分阶段还原：排队→重启替换→旧库保留 .prev）；通知（Webhook Emby 格式事件+重试、Telegram 分类开关+免打扰）；通用设置（自动刮削/备份保留/限速拒绝或只记录/信任反代 IP/内存上限即时生效）；诊断（内存/goroutine/库统计）+ pprof（管理员）；限速 7 类；日志页。`go test ./...` 全绿；本 VM 与 109 镜像 `nova-server:m4`（265 MB）均验证备份→删库→还原→数据回来、定时扫库自动触发。
- M5·Telegram 管理命令（2026-12-01）：长轮询 Bot（通知设置里开，复用 Bot Token）：/status /playing /libraries /tasks /search /users 查询类直接回，/scan /backup /restart 破坏类要二次确认码；白名单（Chat ID 默认在内，可加 TG 用户/群 ID），陌生人命令忽略；设置改了不用重启、10 秒内生效。`go test ./...` 全绿（假 TG 服务器全流程）；本 VM 真跑（假 TG：/status 回复、陌生人忽略、/scan 确认后真扫库）与 109 镜像 `nova-server:m5tg`（265 MB）验证通过。真实 Telegram 需用户自己的 Bot Token，未实测。

## 目录

- `cmd/nova-server/` — 入口
- `internal/config/` — 配置（文件+环境变量）
- `internal/store/` — 数据层与迁移
- `internal/auth/` — 初始化、登录、会话、API 密钥
- `internal/library/` — 媒体库扫描与条目模型
- `internal/playback/` — 本地直放、.strm 302、进度
- `internal/metadata/` — NFO 只读、TMDB 刮削、ffprobe
- `internal/embyapi/` — Emby 兼容协议面
- `internal/admin/` — 管理接口
- `internal/web/` — 内嵌前端
- `migrations/` — 编号 SQL 迁移
- `docs/` — 设计笔记

## 约定

- 后端 Go 单二进制；数据库先 SQLite，预留 PostgreSQL。
- 播放不转码：本地 Range 直放，`.strm` http 302 / 本地路径直放。
- 本 VM 无 Docker：镜像在本地或 109 服务器构建验证，compose 随 M0 补齐。
