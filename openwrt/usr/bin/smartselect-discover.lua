-- 节点智选手动组自动识别：stdin 读 mihomo /proxies JSON，
-- 输出应托管的手动组名（每行一个，排序后）。
-- 规则：type=Selector、名称含「手动」、成员数>=2、不在黑名单。
-- 黑名单经环境变量 SS_BLACKLIST 传入（空格分隔，守护脚本拼默认+UCI 配置）。
-- 解析失败 exit 1，守护脚本据此走写死映射兜底 / 保持现状。
local ok, jsonc = pcall(require, "luci.jsonc")
if not ok then os.exit(1) end

local data = io.read("*a")
if not data or data == "" then os.exit(1) end
local ok2, obj = pcall(jsonc.parse, data)
if not ok2 or type(obj) ~= "table" or type(obj.proxies) ~= "table" then
	os.exit(1)
end

local blacklist = {}
for name in string.gmatch(os.getenv("SS_BLACKLIST") or "", "%S+") do
	blacklist[name] = true
end

local groups = {}
for name, p in pairs(obj.proxies) do
	if type(p) == "table" and p.type == "Selector"
		and string.find(name, "手动", 1, true)
		and type(p.all) == "table" and #p.all >= 2
		and not blacklist[name] then
		groups[#groups + 1] = name
	end
end

table.sort(groups)
for _, name in ipairs(groups) do
	print(name)
end
