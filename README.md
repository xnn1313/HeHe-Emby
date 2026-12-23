# HeHe-Emby

独立 Emby 兼容媒体服务器：自己管媒体库、刮削与播放，不依赖上游 Emby。
业务优先，授权延后。Clean-room 功能级实现，不复制任何第三方代码。

## 状态

- M5x 补完（2026-12-01，用户要求把与 NovaEmby 对照的欠账全做）：封面生成（2×2/3×3 拼图+单图、APNG 动态封面、字体下载+文字、样式编辑）、动态媒体库（类型/标签/年份/评分规则+预览，实时查询即刷新）、片头片尾音频指纹检测（ffmpeg 解码+频带哈希+跨集公共段比对写标记）、豆瓣/MDBList 评分拉取（豆瓣搜索匹配、MDBList 按 TMDB ID，假服务验证；真源待用户 Key/网络）+ SyncMediaInfo 接口（外部工具可推送 mediainfo）、插件系统（ed25519 签名仓库+sha256 校验、隔离进程 stdio JSON 钩子、启停/卸载/崩溃重启）、跨库合并（同 TMDB ID 合并显示+also_in）、个人资料页（改自己密码）、浏览偏好（海报尺寸/默认排序/合并开关，服务端存）、移动端底部导航。`go test ./...` 全绿（含合成剧集指纹检测、签名插件全流程）；本 VM 真跑验证封面/APNG/动态预览；109 镜像 hehe-emby:m5x 已部署（迁移 0006 在内置 PG 上跑通，用户数据完好）。

- 路线图：见目标文档 `ROADMAP.md`（M0 骨架 → M1 媒体库 → M2 播放 → M3 刮削 → M4 管理 → M5 增值）
- 当前：M1 媒体库完成（2026-12-01）：建库（电影/剧集/混合、正常/只读）、增量扫描、只读 NFO+图片+`-mediainfo.json`、删除保护、多版本、浏览/搜索/筛选 API、图片缩小+磁盘缓存（JPEG，WebP 待补）、扫库通知（Emby 格式兼容）+路径映射+延时合并、目录选择器、网页海报墙。`go test ./...` 全绿；本 VM 真跑样本库验证（只读不改媒体目录）；109 Docker 镜像 `hehe-emby:m1`（30.6 MB）构建并跑通。M0 见下条。下一步 M2 播放。
- M1.1 补完（2026-12-01，应用户要求把 M0/M1 欠账清零）：有损 WebP（libwebp，浏览器 Accept 自动走 WebP，无库时回退 JPEG；WebP 源图也能缩放）、图片缓存上限清理、日志落盘+轮转（10MB×3）+下载接口、限速分类接线（login/browse/image/api）、库编辑 API+网页编辑/排序/目录选择器、扫库通知目录级扫描、`config.example.json`。`go test ./...` 全绿；109 镜像 `hehe-emby:m1.1`（36.3 MB，含 libwebp）容器内 WebP 验证通过。仍未做：PostgreSQL 实现（M0 定义即只留接口，等用户拍板外部 DSN 还是内置）。
- 内置 PostgreSQL（2026-12-01，用户拍板学竞品内置）：初始化时可选 SQLite / 内置 PG / 外部 PG（填 DSN）。内置模式由主程序拉起 PostgreSQL 子进程（initdb 首次建库、数据在 `<config>/pgdata`、密码随机生成存 `<config>/pg_password.txt`、只听 127.0.0.1、root 运行时降权到 postgres 用户、退出时优雅停机、重启自动拉起）；Docker 镜像含 PostgreSQL 17。`go test ./...` 全绿（含 PG 存储测试）；本 VM 与 109 容器（`hehe-emby:m2pg`，90.4 MB）均验证：选内置 PG 建管理员→扫库→重启数据还在。
- M2 播放（2026-12-01）：Emby 兼容 API 子集（AuthenticateByName 登录、Views/Items/详情/图片、PlaybackInfo 多版本、直放 Range 拖动、.strm 跳转 302、本地 strm 目标直放、外挂字幕、播放进度/续播/看完 90% 自动标已看、标记已看/收藏、深度删除连文件一起删），网页详情页可直接播放并上报进度。`go test ./...` 全绿（含模拟 Emby 客户端全流程测试）；109 镜像 `hehe-emby:m2`（90.5 MB）验证通过。真实 Emby 客户端（Infuse 等）未实测，需用户真机连一次验收。
- M3 刮削（2026-12-01）：TMDB 在线刮削（管理员设置里填 API Key 和语言；电影/剧集按名+年匹配，已有 TMDB ID 的直接拉详情；季海报、集名/简介/播出日期、演员导演和头像、评分、类型/出品方；图片下载到 `<config>/metadata`，不写媒体目录，只读模式也安全）+ ffprobe 补媒体信息（时长/码率，刮削时自动或单独跑）。网页有刮削设置、库级刮削/ffprobe 按钮、单条重新刮削。`go test ./...` 全绿（含假 TMDB 全流程测试）；109 镜像 `hehe-emby:m3`（263 MB，含 ffmpeg）验证通过。真实 TMDB 未实测（需用户自己的 Key）。
- M3.1 欠账清零（2026-12-01）：修「重扫冲掉刮削结果」（扫描写入按来源分级：锁定 > NFO > 在线 > 文件名，带回归测试）；条目可锁定元数据（扫描/刮削都不动）；正常模式刮削后 NFO 写回媒体目录（Emby 命名，换回 Emby 能读）；按库设刮削语言；优先无文字海报；集剧照（TMDB still，无则 ffmpeg 截图）；未匹配可手动识别（搜候选点选）；人物合并/隐藏；TMDB 反代地址设置页入口；ISO 跳过探测、蓝光 BDMV 目录识别；章节（ffprobe）+ 片头/片尾标记与跳过；字幕上传/删除管理。`go test ./...` 全绿；109 镜像 `hehe-emby:m3.1`（264 MB）验证通过。
- M4 管理后台（2026-12-01）：用户增删改/批量启停改权删/JSON 导入（先预览）/最后管理员保护；设备会话列表+踢下线；每用户同时播放上限（超限 403）；计划任务（扫库/刮削/ffprobe/备份/数据库优化/缓存清理，间隔调度+运行历史+立即跑，扫库后自动刮削开关）；备份还原（在线快照 zip：SQLite VACUUM INTO / PG pg_dump，含配置可选刮削图，保留份数，上传校验，分阶段还原：排队→重启替换→旧库保留 .prev）；通知（Webhook Emby 格式事件+重试、Telegram 分类开关+免打扰）；通用设置（自动刮削/备份保留/限速拒绝或只记录/信任反代 IP/内存上限即时生效）；诊断（内存/goroutine/库统计）+ pprof（管理员）；限速 7 类；日志页。`go test ./...` 全绿；本 VM 与 109 镜像 `hehe-emby:m4`（265 MB）均验证备份→删库→还原→数据回来、定时扫库自动触发。
- M5·Telegram 管理命令（2026-12-01）：长轮询 Bot（通知设置里开，复用 Bot Token）：/status /playing /libraries /tasks /search /users 查询类直接回，/scan /backup /restart 破坏类要二次确认码；白名单（Chat ID 默认在内，可加 TG 用户/群 ID），陌生人命令忽略；设置改了不用重启、10 秒内生效。`go test ./...` 全绿（假 TG 服务器全流程）；本 VM 真跑（假 TG：/status 回复、陌生人忽略、/scan 确认后真扫库）与 109 镜像 `hehe-emby:m5tg`（265 MB）验证通过。真实 Telegram 需用户自己的 Bot Token，未实测。

## 性能与限速（0.12.0，Batch 4a）

- 列表 N+1 消除：Items 分页的海报标签/版本数/子项数/时长/类型·出品方/系列·季名/用户数据按页批量预加载（IN 查询，400 一块），一页约 8 条查询与条数无关；媒体库列表（路径/计数/封面）、Views 封面标签、用户列表的库权限、NextUp 首集同理批量/单查。DTO 输出不变，有查询数上限回归测试守着。
- 鉴权写节流：session `last_seen_at` 与 API key `last_used_at` 每会话/每 key 最多 5 分钟写一次（进程内守卫），不再每请求 UPDATE；管理端会话列表的活跃时间最多滞后 5 分钟。
- 限速按用户+分类：已登录按用户（API key 按 key）分桶，同步分页/海报墙/Range 播放/字幕各走各的桶，同 NAT 用户互不挤占；未登录与登录/初始化保持严格按 IP。阈值（持续速率/突发）：sync 30/s·120、browse 20/s·120、image 60/s·300、playback 30/s·60、subtitle 30/s·60、api 20/s·120、admin 10/s·60；匿名 IP 分别为 10/s·60、10/s·60、20/s·120、5/s·30、10/s·30、10/s·60、5/s·30；login 5/min·5、AuthenticateByName 30/min·10（永远按 IP）。429 带真实 Retry-After 秒数。
- SQLite：WAL + busy_timeout(5s) + synchronous(NORMAL)，连接池放开到 8（WAL 下多读一写，写写冲突在 busy_timeout 内排队；显式事务（启动迁移、扫库轮次）以 `_txlock=immediate` 先拿写锁）。未拆独立读池：全站共用一个 DB 句柄，逐调用点分流读写风险远大于收益。

## 扫库（0.12.1，Batch 4b）

- 事务化扫库：一轮的条目/文件 upsert、删除、空容器清理在同一事务提交，任一步失败整轮回滚（扫描记录标 failed），不留半成品状态。删除保护不变：根目录不可达/任何 walk 错误（含媒体软链断链）整轮跳过删除，缺失 >50%（且 >10 文件）同样跳过。
- 符号链接遍历：跟随软链目录/文件（115 软链布局），按 device+inode 防环与防重复（同一真实目录只走一次，同层真实目录优先于软链，条目键在真实路径上）；断链的媒体软链算 walk 错误走删除保护，断链的海报/NFO 软链忽略。
- 混合库逐文件分组：集号命名/季目录/tvshow.nfo 决定剧集归属，不再整顶层目录一刀切——与季目录同放的独立电影不被吞、相邻多部剧不合并、根目录散集归剧集；容器目录里的独立电影用文件名作标题。
- Extras 排除：extras/trailers/featurettes/花絮等目录与 `-sample`/`-trailer` 后缀文件不建条目，不污染计数/Latest；标题以 Trailer 开头的剧集（如 Trailer Park Boys）不受影响。
- 季合并：`Season 1`/`第1季`/`第一季`/`S01` 按 (剧集, 季号) 合并为一个 Season，旧的重复季行在集重挂后自动清理；集 NFO 的 season/episode 在分组前生效。中文集号命名（第X季第Y集/第Y集/EPY）可识别。
- 陈旧刷新：`.strm` 按内容哈希判变（同长度同 mtime 的直链刷新也能更新）；`-mediainfo.json` 按 size+mtime 判变重读；文件仅 touch 或 sidecar 删除不清已有 mediainfo，size 变化才清并重进 ffprobe 队列；未变文件不重读不重探。迁移 0012 给 item_files 加 content_hash。

## 刮削（0.12.2，Batch 4c）

- 匹配置信度：搜索匹配按 0.55·标题相似度（本地化标题与 original_title 都比）+ 0.35·年份（同年 1、差 1 年 0.5、未知 0.5、差 >1 年 0 且总分封顶）+ 0.10·类型（media_type 不符封顶）打分，低于阈值（设置 `scrape_match_threshold`，默认 0.60，元数据设置页可调）不自动应用：条目保持未匹配，最佳候选（TMDB ID/名/分数）记录在条目上待手动识别，详情页有提示。NFO/已有 TMDB ID、手动识别选定的 ID 直达详情，不走评分。
- 未匹配退避：未匹配/低置信/提供方失败都持久化尝试次数与下次重试时间（迁移 0013），间隔 1h 起指数翻倍、上限 7 天；定时/整库刮削跳过未到期条目，单条手动重刮无视退避立即执行；成功后清零。
- 新集补刮：已匹配剧集新增未刮集时，整库/单条刮削只拉含新集的季补集名/简介/播出日期/剧照（新季补季海报），不重拉剧集详情/演职员；TMDB 尚无对应集时对剧集 engage 退避，避免每轮空拉。
- 并发与队列可见性：整库刮削走有界 worker 池（设置 `scrape_workers`，默认 4，1–16）；`GET /api/admin/scrape/status`（可带 `library_id`）返回 queued/running/done/failed（进程累计）+ pending/waiting_backoff/needs_review/episode_backfill/matched（库内计数），库刮削状态接口与网页进度行同步展示排队/运行/待识别/退避等待数。

## 人物外部 ID（0.13.0，Batch 5a）

- 数据模型（迁移 0014，SQLite/PG 双份）：`people` 新增 `provider_ids`（JSON，小写 provider 键，如 `{"imdb":"nm0000206","tmdb":"11"}`，可含 tvdb/douban/wikidata 等）与 `imdb_id` 列；`tmdb_id`/`imdb_id` 与 JSON 同步维护并建索引，存量 `tmdb_id` 回填进 JSON。`name` 的 UNIQUE 约束去掉——身份认外部 ID，同名不同人（不同 TMDB/IMDb ID）可共存；无外部 ID 时才按精确姓名匹配（同名多行取最早一行）。
- 刮削填充：credits 只有 TMDB ID，IMDb/wikidata 等从 TMDB `/person/{id}`（append external_ids）补；已存 IMDb ID 的人物跳过拉取，成功结果进程内缓存，拉取失败不阻塞刮削（下轮重试）。头像文件按外部 ID 命名（`metadata/people/<tmdb>.jpg`，无 TMDB 时 `imdb-<id>.jpg`），同名不串图；credits 无头像时用 person detail 的 profile 兜底。
- NFO 往返：actor 的 `<uniqueid type="tmdb|imdb|...">` 子元素读写往返（也认 `<tmdbid>`/`<imdbid>` 子元素）；扫库按外部 ID 认人，同名异人分开、改名重复合并。
- DTO：Person DTO、条目详情 `People[]`、Search/Hints 人物都带 `ProviderIds`（Emby 拼写 `Tmdb`/`Imdb`/`Tvdb`/`Douban`/...），无外部 ID 时省略。
- 按外部 ID 检索（Emby 无标准参数，以下拼写全支持、AND 组合）：`GET /emby/Persons?TmdbId=11`、`?ImdbId=nm0000206`、`?ProviderIds=Tmdb:11,Imdb:nm0000206`（也认 `key=value`、`;` 分隔与 JSON 对象形式）；条目侧 `GET /emby/Users/{id}/Items?PersonTmdbId=11` / `?PersonImdbId=` / `?PersonProviderIds=`。仍受库可见性限制。
- 合并去重：upsert 时不同外部 ID 指向不同行（tmdb→A、imdb→B）即证明同一人，事务内自动合并；手动合并（`POST /api/people/merge`）同样事务化，item 关联迁移、外部 ID 取并集（目标优先）、头像保留（目标文件不存在时用来源的）。存量重复用 `POST /api/people/dedupe`（管理员）一键清理：按共享外部 ID 分组（传递闭包），每组保留可见/有头像/关联最多的一行，单事务完成，返回合并掉的行数；无外部 ID 的人物永不按姓名自动合并。

## 第五批对照补丁（0.13.2，Batch 5 小八对照）

- **字幕去重反转**：0.13.1 按语言+格式隐藏内嵌轨的规则错误，已反转。内嵌 + 外挂同语言并存合法（`IsExternal`/`DeliveryMethod` 区分），两条都呈现；只去**同源重复**——同一外挂文件两条（canonical 路径/同 inode，含软硬链接）、mediainfo 混入外挂轨（流带外挂 filename）、同 Index 重复流。判定键是文件路径/来源，不是语言+格式；`Film.chi.srt`+`Film.zh.srt`、内嵌 chi+外挂 chi.srt 都保留。Index 不重排、`DefaultSubtitleStreamIndex` 不漂移（默认不跨轨转移）、被删外挂旧 Index 明确 404、Infuse 空格式 `Stream.` 与 VidHub `DeliveryUrl` 均 200、Range 206。
- **mediainfo 只含内嵌**：写入时清洗（scan 读 `-mediainfo.json`、`SyncMediaInfo`、ffprobe 回写都走 `SanitizeMediainfoJSON`）：ffprobe 形态去掉带外挂 filename 的字幕流与重复 Index，Emby 形态去掉 `IsExternal`/`DeliveryMethod=External` 字幕条目；重复应用同一 payload 幂等不增轨。存量污染呈现时隐藏、自检计数，`POST /api/admin/self-check/repair-mediainfo` 先 `dry_run:true` 预览再 `dry_run:false` 修复（分开两步）。
- **AnyProviderIdEquals**（Emby 口径）：`GET /emby/Items?AnyProviderIdEquals=imdb.nm0000206,tmdb.123`（逗号多值命中任一、provider 大小写不敏感、IMDb nm 前缀保留）；配 `IncludeItemTypes=Person` 查人（Items 与 `/emby/Persons` 都支持），不带 Person 时按条目自身外部 ID 查（含 tvdb/未知 provider）。仍受库可见性限制。`PersonIds` 仍是内部 ID 查作品。
- **条目外部 ID 全量**（迁移 0015）：`items.provider_ids` JSON 存全部 provider（未知 NFO `uniqueid` 不再丢，往返无损），tmdb/imdb/douban 列同步；刮削/刷新合并外部 ID、空值不覆盖（只给 TMDB 保留 IMDb/tvdb/未知键）；DTO `ProviderIds` 键 `Tmdb`/`Imdb`/`Tvdb`/未知键首字母大写、值字符串。剧集刮削补 Tvdb。
- **Person 完整 DTO**：`PremiereDate`=出生、`EndDate`=逝世、`ProductionLocations`=[出生地]（TMDB person detail 填充，迁移 0015 加列，合并时补空）；人物收藏（`person_user_data`，FavoriteItems 端点可收藏人物、合并后不丢、`IncludeItemTypes=Person&Filters=IsFavorite` 可查）。注意人物与条目共用整数 ID 空间，收藏端点在 ID 碰撞时按条目处理（已知 deferral）。
- **自检扩展**：同源重复轨、mediainfo 不一致（污染文件/条数）、字幕缺失（无任何字幕轨）计数+示例；dry-run 与修复分开（见上）。待识别新增重试（清退避）/取消候选（`POST /api/admin/pending-identification/{id}/retry|cancel`），网页待识别页有按钮。
- 存量零重扫：迁移 0015 纯加列+回填，旧行 provider_ids 未回填时读路径由热列推导，升级不要求重扫。

## 目录

- `cmd/hehe-emby/` — 入口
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
