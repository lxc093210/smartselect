'use strict';
'require view';
'require form';
'require fs';
'require poll';
'require rpc';
'require ui';
'require uci';

var callServiceList = rpc.declare({
	object: 'service',
	method: 'list',
	params: ['name'],
	expect: { '': {} }
});

var openDrawers = {};

// 服务未 enable 时 procd 未注册 reload trigger，uci.apply() 的通知无人接收，
// 开关只改配置不起停进程。保存后必须显式同步 init 服务状态与 enabled 对齐。
function syncServiceState(enabled) {
	var on = (enabled === '1' || enabled === 1 || enabled === true);
	function execChecked(args) {
		return fs.exec('/etc/init.d/smartselect', args).then(function (res) {
			if (res && typeof res.code === 'number' && res.code !== 0)
				throw new Error('init ' + args[0] + ' 退出码 ' + res.code + (res.stderr ? '：' + res.stderr : ''));
			return res;
		});
	}
	return execChecked([on ? 'enable' : 'disable']).then(function () {
		return execChecked([on ? 'start' : 'stop']);
	});
}

// 开关防重复点击：poll 每 8 秒重绘状态区会丢掉按钮 disabled，
// 若不设全局守卫，切换途中再点一次会把刚关的又打开（2026-12-26 实踩）。
var powerToggling = false;

// 顶部开关改了 UCI 后，同步表单里 enabled 复选框，避免之后保存表单把旧值写回 resurrect。
function syncFormEnabledCheckbox(on) {
	var boxes = document.querySelectorAll('input[type="checkbox"]');
	for (var i = 0; i < boxes.length; i++) {
		var id = boxes[i].id || '';
		if (id.indexOf('smartselect') >= 0 && id.indexOf('enabled') >= 0 && id.indexOf('learning') < 0)
			boxes[i].checked = !!on;
	}
}
	var avoidMap = {};
	function loadAvoid() { return fs.read('/tmp/smartselect_avoid.json').then(function (t) { try { avoidMap = JSON.parse(t || '{}'); } catch (e) { avoidMap = {}; } }).catch(function () { avoidMap = {}; }); }
	loadAvoid();

function injectCoolStyles() {
	if (document.getElementById('smartselect-cool-css')) return;
	var css = [
		'@keyframes ssPulse { 0% { box-shadow: 0 0 0 0 rgba(34,197,94,0.7); } 70% { box-shadow: 0 0 0 8px rgba(34,197,94,0); } 100% { box-shadow: 0 0 0 0 rgba(34,197,94,0); } }',
		'.ss-hero { background: linear-gradient(135deg, #0f172a 0%, #1e293b 55%, #172554 100%); color: #f8fafc; border-radius: 14px; padding: 16px 18px; margin-bottom: 14px; border: 1px solid rgba(56,189,248,0.22); box-shadow: 0 8px 24px rgba(15,23,42,0.18); }',
		'.ss-hero-top { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; justify-content: space-between; }',
		'.ss-hero-title { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }',
		'.ss-dot { width: 10px; height: 10px; border-radius: 50%; display: inline-block; flex-shrink: 0; }',
		'.ss-dot-live { background: #22c55e; animation: ssPulse 2s infinite; }',
		'.ss-dot-stop { background: #ef4444; }',
		'.ss-ver-pill { padding: 2px 9px; border-radius: 999px; font-size: 11px; font-weight: 700; letter-spacing: 0.4px; background: rgba(56,189,248,0.18); color: #38bdf8; border: 1px solid rgba(56,189,248,0.35); }',
		'.ss-slot-pill { padding: 2px 10px; border-radius: 999px; font-size: 11px; background: rgba(99,102,241,0.22); color: #c7d2fe; border: 1px solid rgba(129,140,248,0.35); }',
		'.ss-hero-btn { background: rgba(255,255,255,0.09) !important; color: #e2e8f0 !important; border: 1px solid rgba(255,255,255,0.18) !important; border-radius: 8px !important; padding: 4px 11px !important; font-size: 12px !important; cursor: pointer; transition: all 0.15s; }',
		'.ss-hero-btn:hover { background: rgba(56,189,248,0.22) !important; border-color: rgba(56,189,248,0.5) !important; color: #fff !important; }',
		'.ss-kpi-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(135px, 1fr)); gap: 10px; margin-top: 14px; }',
		'.ss-kpi { background: rgba(255,255,255,0.05); border: 1px solid rgba(255,255,255,0.09); border-radius: 10px; padding: 10px 12px; }',
		'.ss-kpi-label { font-size: 11px; color: #94a3b8; margin-bottom: 3px; }',
		'.ss-kpi-val { font-size: 18px; font-weight: 700; color: #f8fafc; line-height: 1.2; }',
		'.ss-kpi-sub { font-size: 11px; color: #64748b; margin-top: 2px; }',
		'.ss-card { border: 1px solid rgba(148,163,184,0.28); border-radius: 11px; margin-bottom: 10px; overflow: hidden; transition: border-color 0.15s, box-shadow 0.15s; background: rgba(128,128,128,0.02); }',
		'.ss-card:hover { border-color: rgba(56,189,248,0.45); box-shadow: 0 4px 14px rgba(15,23,42,0.06); }',
		'.ss-card-head { display: flex; justify-content: space-between; align-items: center; padding: 11px 14px; cursor: pointer; user-select: none; flex-wrap: wrap; gap: 8px; }',
		'.ss-score-wrap { display: inline-flex; align-items: center; gap: 7px; min-width: 92px; }',
		'.ss-score-bar { width: 48px; height: 6px; border-radius: 999px; background: rgba(148,163,184,0.22); overflow: hidden; display: inline-block; vertical-align: middle; }',
		'.ss-score-fill { height: 100%; border-radius: 999px; transition: width 0.3s ease; }',
		'.ss-action-pill { font-size: 11px; font-weight: 600; padding: 2px 9px; border-radius: 999px; white-space: nowrap; }',
		'.ss-term { margin-top: 12px; background: #0b1120; color: #cbd5e1; border-radius: 12px; border: 1px solid rgba(56,189,248,0.18); overflow: hidden; }',
		'.ss-term-bar { display: flex; align-items: center; justify-content: space-between; padding: 7px 12px; background: rgba(255,255,255,0.04); border-bottom: 1px solid rgba(255,255,255,0.07); font-size: 12px; color: #94a3b8; }',
		'.ss-term-dots { display: inline-flex; gap: 5px; align-items: center; }',
		'.ss-term-dots i { width: 8px; height: 8px; border-radius: 50%; display: inline-block; }',
		'.ss-term-pre { margin: 0 !important; padding: 10px 12px !important; max-height: 190px; overflow: auto; font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 12px; line-height: 1.55; background: transparent !important; border: none !important; color: #cbd5e1; }',
		'@media (max-width: 640px) { .ss-hero { padding: 12px 13px; } .ss-kpi-val { font-size: 15px; } .ss-card-head { padding: 10px; } }'
	].join('\n');
	var st = document.createElement('style');
	st.id = 'smartselect-cool-css';
	st.textContent = css;
	document.head.appendChild(st);
}

function isServiceRunning(res) {
	try {
		var instances = res.smartselect.instances;
		for (var k in instances) {
			if (instances[k].running) return true;
		}
	} catch (e) {}
	return false;
}

function scoreColor(val) {
	if (val >= 80) return '#22c55e';
	if (val >= 55) return '#f59e0b';
	return '#ef4444';
}

function buildNodeBadges(n, compact) {
	var badges = [];
	if (n.cooldown) {
		badges.push(E('span', {
			'style': 'display:inline-block;margin-left:6px;padding:1px 7px;border-radius:999px;font-size:11px;font-weight:600;background:rgba(239,68,68,0.14);color:#ef4444;border:1px solid rgba(239,68,68,0.28);'
		}, compact ? '冷却 -10' : ('冷却 ' + n.cooldown + ' (-10)')));
	}
	if (n.bw_mbps !== undefined && n.bw_mbps !== null && Number(n.bw_mbps) > 0) {
		var bwText = '⚡ ' + Number(n.bw_mbps).toFixed(1) + 'M';
		var hasBonus = (n.bw_bonus !== undefined && n.bw_bonus !== null && Number(n.bw_bonus) > 0);
		if (hasBonus) bwText += ' +' + Number(n.bw_bonus).toFixed(1);
		badges.push(E('span', {
			'style': 'display:inline-block;margin-left:6px;padding:1px 7px;border-radius:999px;font-size:11px;font-weight:600;' +
				(hasBonus
					? 'background:rgba(14,165,233,0.15);color:#0ea5e9;border:1px solid rgba(14,165,233,0.3);'
					: 'background:rgba(100,116,139,0.14);color:#64748b;border:1px solid rgba(100,116,139,0.22);')
		}, bwText));
	}
	return badges;
}

// 抽屉式纵向折叠多选控件（桌面/移动端自适应），groups 与 lock_groups 共用。
function attachDrawerMultiValue(opt, items) {
	opt.renderWidget = function (section_id, option_index, cfgvalue) {
		var selected = {};
		L.toArray(cfgvalue != null ? cfgvalue : this.default).forEach(function (v) {
			if (v) selected[String(v)] = true;
		});

		var allItems = items.slice();
		var known = {};
		allItems.forEach(function (it) { known[it.key] = true; });
		Object.keys(selected).forEach(function (k) {
			if (!known[k]) allItems.push({ key: k, label: k });
		});

		var isOpen = false;
		var checkboxes = [];

		var wrapper = E('div', {
			'id': this.cbid(section_id),
			'style': 'border:1px solid rgba(148,163,184,0.32);border-radius:10px;overflow:hidden;max-width:100%;'
		});

		var arrowEl = E('span', { 'style': 'display:inline-block;width:14px;font-size:11px;color:#64748b;flex-shrink:0;' }, '▶');
		var countBadge = E('span', {
			'style': 'display:inline-block;padding:1px 9px;border-radius:999px;font-size:12px;font-weight:600;background:rgba(59,130,246,0.14);color:#2563eb;flex-shrink:0;'
		}, '');
		var previewEl = E('span', {
			'style': 'font-size:12px;color:#64748b;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;flex:1 1 auto;min-width:0;'
		}, '');
		var toggleHint = E('span', { 'style': 'font-size:12px;color:#3b82f6;font-weight:600;flex-shrink:0;margin-left:6px;' }, '展开勾选');

		var drawerBody = E('div', {
			'style': 'display:none;padding:10px;border-top:1px solid rgba(148,163,184,0.2);background:rgba(128,128,128,0.03);'
		});

		var pillGrid = E('div', { 'style': 'display:flex;flex-direction:column;gap:6px;' });

		var applyStyle = function (pill, checked) {
			pill.style.border = checked ? '1px solid #3b82f6' : '1px solid rgba(148,163,184,0.28)';
			pill.style.background = checked ? 'rgba(59,130,246,0.12)' : 'rgba(128,128,128,0.04)';
			pill.style.color = checked ? '#2563eb' : 'inherit';
			pill.style.fontWeight = checked ? '600' : 'normal';
		};

		var updateHeader = function () {
			var names = [];
			checkboxes.forEach(function (item) {
				if (item.cb.checked) names.push(item.key);
			});
			countBadge.textContent = '已选 ' + names.length + '/' + allItems.length;
			previewEl.textContent = names.length > 0 ? names.join('、') : '未选择任何分组';
		};

		allItems.forEach(function (it) {
			var checked = !!selected[it.key];
			var cb = E('input', {
				'type': 'checkbox',
				'value': it.key,
				'checked': checked ? 'checked' : null,
				'style': 'margin:0;cursor:pointer;accent-color:#3b82f6;flex-shrink:0;'
			});
			var pill = E('label', {
				'style': 'display:flex;align-items:center;gap:8px;width:100%;box-sizing:border-box;padding:8px 11px;border-radius:8px;cursor:pointer;user-select:none;font-size:13px;line-height:1.3;transition:all 0.15s;'
			}, [cb, E('span', { 'style': 'overflow:hidden;text-overflow:ellipsis;white-space:nowrap;' }, it.label)]);
			applyStyle(pill, checked);
			cb.addEventListener('change', function () {
				applyStyle(pill, cb.checked);
				updateHeader();
			});
			checkboxes.push({ key: it.key, cb: cb, pill: pill });
			pillGrid.appendChild(pill);
		});

		var toolbar = E('div', {
			'style': 'display:flex;justify-content:flex-end;gap:12px;margin-top:8px;padding-top:6px;border-top:1px dashed rgba(148,163,184,0.24);font-size:12px;'
		}, [
			E('a', {
				'href': '#',
				'style': 'color:#3b82f6;text-decoration:none;font-weight:600;',
				'click': function (ev) {
					ev.preventDefault();
					checkboxes.forEach(function (item) {
						item.cb.checked = true;
						applyStyle(item.pill, true);
					});
					updateHeader();
				}
			}, '全选'),
			E('a', {
				'href': '#',
				'style': 'color:#64748b;text-decoration:none;',
				'click': function (ev) {
					ev.preventDefault();
					checkboxes.forEach(function (item) {
						item.cb.checked = false;
						applyStyle(item.pill, false);
					});
					updateHeader();
				}
			}, '清空')
		]);

		drawerBody.appendChild(pillGrid);
		drawerBody.appendChild(toolbar);

		var headerBar = E('div', {
			'style': 'display:flex;align-items:center;gap:8px;padding:9px 11px;cursor:pointer;user-select:none;',
			'click': function () {
				isOpen = !isOpen;
				drawerBody.style.display = isOpen ? 'block' : 'none';
				arrowEl.textContent = isOpen ? '▼' : '▶';
				toggleHint.textContent = isOpen ? '收起' : '展开勾选';
			}
		}, [arrowEl, countBadge, previewEl, toggleHint]);

		updateHeader();
		wrapper.appendChild(headerBar);
		wrapper.appendChild(drawerBody);
		return wrapper;
	};

	opt.formvalue = function (section_id) {
		var container = document.getElementById(this.cbid(section_id));
		if (!container) return [];
		var vals = [];
		container.querySelectorAll('input[type="checkbox"]').forEach(function (cb) {
			if (cb.checked) vals.push(cb.value);
		});
		return vals;
	};

	opt.isValid = function () { return true; };
}

function buildActionPill(action, err) {
	if (err) {
		return E('span', {
			'class': 'ss-action-pill',
			'style': 'background:rgba(239,68,68,0.15);color:#ef4444;border:1px solid rgba(239,68,68,0.3);'
		}, '错误：' + err);
	}
	var txt = action || '保持当前';
	var style = 'background:rgba(100,116,139,0.12);color:#64748b;border:1px solid rgba(100,116,139,0.22);';
	if (txt.indexOf('已切换至') !== -1 || txt.indexOf('已热切换') !== -1) {
		style = 'background:rgba(34,197,94,0.15);color:#16a34a;border:1px solid rgba(34,197,94,0.32);';
	} else if (txt.indexOf('锁定') !== -1 || txt.indexOf('手动优先') !== -1 || txt.indexOf('手动保护') !== -1 || txt.indexOf('不接管') !== -1) {
		style = 'background:rgba(168,85,247,0.15);color:#9333ea;border:1px solid rgba(168,85,247,0.35);';
	} else if (txt.indexOf('变差') !== -1 || txt.indexOf('观察') !== -1 || txt.indexOf('本地断网') !== -1 || txt.indexOf('无可用备用') !== -1) {
		style = 'background:rgba(245,158,11,0.16);color:#d97706;border:1px solid rgba(245,158,11,0.35);';
	} else if (txt.indexOf('失败') !== -1 || txt.indexOf('异常') !== -1) {
		style = 'background:rgba(239,68,68,0.15);color:#ef4444;border:1px solid rgba(239,68,68,0.3);';
	}
	return E('span', { 'class': 'ss-action-pill', 'style': style }, txt);
}

function renderColoredLogLines(logText) {
	if (!logText || !logText.trim()) {
		return [E('div', { 'style': 'color:#64748b;' }, '暂无运行与切换日志')];
	}
	var lines = logText.trim().split('\n').slice(-25);
	return lines.map(function (line) {
		var m = line.match(/^(\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2}:\d{2})\s+(.*)$/);
		var ts = m ? m[1] : '';
		var body = m ? m[2] : line;
		var color = '#cbd5e1';
		if (body.indexOf('->') !== -1) color = '#4ade80';
		else if (body.indexOf('[闭环]') !== -1) color = '#fbbf24';
		else if (body.indexOf('[带宽]') !== -1) color = '#38bdf8';
		else if (body.indexOf('启动') !== -1) color = '#a78bfa';
		else if (body.indexOf('失败') !== -1 || body.indexOf('错误') !== -1) color = '#f87171';
		return E('div', { 'style': 'word-break:break-all;' }, [
			ts ? E('span', { 'style': 'color:#64748b;margin-right:8px;' }, ts) : '',
			E('span', { 'style': 'color:' + color + ';' }, body)
		]);
	});
}

function rerenderStatusBox(running, statusObj, logText) {
	var box = document.getElementById('smartselect-status-box');
	if (!box) return;
	var prevPre = document.getElementById('smartselect-log-pre');
	var prevScrollTop = null;
	var wasAtBottom = false;
	if (prevPre) {
		prevScrollTop = prevPre.scrollTop;
		wasAtBottom = (prevPre.scrollHeight - prevPre.scrollTop - prevPre.clientHeight) < 10;
	}
	box.innerHTML = '';
	box.appendChild(renderStatusPanel(running, statusObj, logText));
	var nextPre = document.getElementById('smartselect-log-pre');
	if (nextPre && prevScrollTop !== null) {
		nextPre.scrollTop = wasAtBottom ? nextPre.scrollHeight : prevScrollTop;
	}
}

function renderStatusPanel(running, statusObj, logText) {
	var groups = (statusObj && Array.isArray(statusObj.groups)) ? statusObj.groups : [];

	// 计算 Hero 顶部 KPI
	var totalNodes = 0, scoreSum = 0, scoreCnt = 0, maxBw = 0, cooldownCnt = 0;
	groups.forEach(function (g) {
		totalNodes += (g.total_nodes || (g.nodes ? g.nodes.length : 0));
		if (typeof g.now_score === 'number') {
			scoreSum += g.now_score;
			scoreCnt++;
		}
		(g.nodes || []).forEach(function (n) {
			if (n.bw_mbps && Number(n.bw_mbps) > maxBw) maxBw = Number(n.bw_mbps);
			if (n.cooldown) cooldownCnt++;
		});
	});
	var avgScore = scoreCnt > 0 ? (scoreSum / scoreCnt).toFixed(1) : '-';

	var anyOpen = groups.some(function (g) { return !!openDrawers[g.name]; });
	var toggleAllBtn = E('button', {
		'class': 'ss-hero-btn',
		'type': 'button',
		'click': function () {
			var nextState = !anyOpen;
			groups.forEach(function (g) { openDrawers[g.name] = nextState; });
			rerenderStatusBox(running, statusObj, logText);
		}
	}, anyOpen ? '收起全部' : '展开全部');

	var powerBtn = E('button', {
		'class': 'ss-hero-btn',
		'type': 'button',
		'style': running
			? 'background:rgba(34,197,94,0.22) !important;border-color:rgba(34,197,94,0.55) !important;color:#bbf7d0 !important;font-weight:700;'
			: 'background:rgba(239,68,68,0.20) !important;border-color:rgba(239,68,68,0.55) !important;color:#fecaca !important;font-weight:700;',
		'click': function () {
			if (powerToggling) return;
			powerToggling = true;
			powerBtn.disabled = true;
			powerBtn.textContent = '切换中...';
			var next = null;
			// 以点击瞬间的 UCI enabled 为准，不用渲染时闭包的 running（poll 重绘/进程启停延迟都会让它过期）
			uci.unload('smartselect');
			uci.load('smartselect').then(function () {
				var cur = uci.get('smartselect', 'global', 'enabled');
				next = (cur === '1' || cur === 1 || cur === true) ? '0' : '1';
				uci.set('smartselect', 'global', 'enabled', next);
				return uci.save();
			}).then(function () {
				return uci.apply();
			}).then(function () {
				return syncServiceState(next);
			}).then(function () {
				syncFormEnabledCheckbox(next === '1');
				powerBtn.textContent = next === '1' ? '智选开 · 点击关闭' : '智选关 · 点击开启';
				ui.addNotification(null, E('p', next === '1' ? '节点智选已开启，守护进程启动中。' : '节点智选已关闭，节点保持当前选中不再自动切换。'), 'info');
			}).catch(function (err) {
				ui.addNotification(null, E('p', '开关切换失败：' + err.message), 'danger');
			}).then(function () {
				// 延迟解锁，等 poll 重绘拿到新状态，避免连点把开关又切回去
				window.setTimeout(function () { powerToggling = false; }, 3000);
			});
		}
	}, powerToggling ? '切换中...' : (running ? '智选开 · 点击关闭' : '智选关 · 点击开启'));

	var reprobeBtn = E('button', {
		'class': 'ss-hero-btn',
		'type': 'button',
		'click': function () {
			fs.write('/tmp/smartselect_reprobe', '1\n').then(function () {
				ui.addNotification(null, E('p', '已提交立即复测，全组马上复测一轮。'), 'info');
			}).catch(function (err) {
				ui.addNotification(null, E('p', '复测失败：' + err.message), 'danger');
			});
		}
	}, '立即复测');

	var resetBtn = E('button', {
		'class': 'ss-hero-btn',
		'type': 'button',
		'click': function () {
			fs.write('/tmp/smartselect_reset_learning', '1\n').then(function () {
				ui.addNotification(null, E('p', '已提交重置请求，10 秒内将清空所有 24 小时历史学习记忆。'), 'info');
			}).catch(function (err) {
				ui.addNotification(null, E('p', '重置失败：' + err.message), 'danger');
			});
		}
	}, '重置学习记忆');

	var hero = E('div', { 'class': 'ss-hero' }, [
		E('div', { 'class': 'ss-hero-top' }, [
			E('div', { 'class': 'ss-hero-title' }, [
				E('span', { 'class': 'ss-dot ' + (running ? 'ss-dot-live' : 'ss-dot-stop') }),
				E('span', { 'style': 'font-size:16px;font-weight:700;letter-spacing:0.3px;' }, '节点智选控制台'),
				E('span', { 'class': 'ss-ver-pill' }, 'v' + ((statusObj && statusObj.version) || '2.7')),
				E('span', { 'class': 'ss-slot-pill' },
					statusObj && statusObj.learning_enabled
						? ('24h 自学习 · ' + (statusObj.hour_slot || '--'))
						: '纯实时模式')
			]),
			E('div', { 'style': 'display:flex;align-items:center;gap:8px;flex-wrap:wrap;' }, [
				E('span', { 'style': 'font-size:11px;color:#94a3b8;' },
					statusObj && statusObj.updated_at ? ('更新于 ' + statusObj.updated_at) : '等待首轮测速...'),
				powerBtn,
				toggleAllBtn,
				reprobeBtn,
				resetBtn
			])
		]),
		E('div', { 'class': 'ss-kpi-grid' }, [
			E('div', { 'class': 'ss-kpi' }, [
				E('div', { 'class': 'ss-kpi-label' }, '托管分组 / 总节点'),
				E('div', { 'class': 'ss-kpi-val' }, groups.length + ' 组 · ' + totalNodes),
				E('div', { 'class': 'ss-kpi-sub' }, running ? '只盯当前节点，连续变差才切' : '守护进程已停止')
			]),
			E('div', { 'class': 'ss-kpi' }, [
				E('div', { 'class': 'ss-kpi-label' }, '当前平均综合分'),
				E('div', { 'class': 'ss-kpi-val', 'style': 'color:' + (avgScore === '-' ? '#f8fafc' : scoreColor(Number(avgScore))) + ';' }, avgScore === '-' ? '-' : (avgScore + ' 分')),
				E('div', { 'class': 'ss-kpi-sub' }, cooldownCnt > 0 ? (cooldownCnt + ' 个节点冷却中') : '全组无冷却异常')
			]),
			E('div', { 'class': 'ss-kpi' }, [
				E('div', { 'class': 'ss-kpi-label' }, '峰值实测吞吐'),
				E('div', { 'class': 'ss-kpi-val', 'style': 'color:#38bdf8;' }, maxBw > 0 ? (maxBw.toFixed(1) + ' Mbps') : '采集待命中'),
				E('div', { 'class': 'ss-kpi-sub' }, '零流量被动真实感知')
			]),
			E('div', { 'class': 'ss-kpi' }, [
				E('div', { 'class': 'ss-kpi-label' }, '探测与闭环频率'),
				E('div', { 'class': 'ss-kpi-val' }, (statusObj && (statusObj.watch_interval || statusObj.interval) || 60) + 's 盯当前 / ' + (statusObj && statusObj.scan_interval || 1200) + 's 扫描 / ' + (statusObj && statusObj.probes || 6) + '包'),
				E('div', { 'class': 'ss-kpi-sub' }, '少测少切 · 手动优先')
			])
		])
	]);

	var cards = [];
	if (groups.length === 0) {
		cards.push(E('div', { 'style': 'color:#888;padding:12px 4px;' }, '当前未勾选任何托管分组，请在下方「节点组选择」里勾选并保存。'));
	}

	groups.forEach(function (g) {
		var isOpen = !!openDrawers[g.name];
		var rows = [];
		var curNode = null;
		(g.nodes || []).forEach(function (n) {
			var isNow = (n.name === g.now);
			if (isNow) curNode = n;
			var lossCol = n.loss === 0 ? '#16a34a' : (n.loss < 50 ? '#d97706' : '#dc2626');
			var scVal = Number(n.score || 0);
			var scCol = scoreColor(scVal);
			var pct = Math.max(0, Math.min(100, scVal));
			var liveStr = (n.live_score !== undefined) ? Number(n.live_score).toFixed(1) : scVal.toFixed(1);
			var histStr = (n.hist_score !== undefined)
				? (Number(n.hist_score).toFixed(1) + ' (' + (n.hist_samples || 0) + '次)')
				: '-';
			var nameCellChildren = [ (isNow ? '★ ' : '') + n.name ].concat(buildNodeBadges(n, false));
			rows.push(E('tr', {
				'style': isNow ? 'background:rgba(34,197,94,0.10);font-weight:600;' : ''
			}, [
				E('td', { 'class': 'td' }, nameCellChildren),
				E('td', { 'class': 'td', 'style': 'color:' + lossCol + ';white-space:nowrap;' }, n.loss + '% (' + n.ok + '/' + n.total + ')'),
				E('td', { 'class': 'td', 'style': 'white-space:nowrap;' }, n.avg > 0 ? (n.avg + ' ms') : '超时'),
				E('td', { 'class': 'td', 'style': 'white-space:nowrap;' }, n.avg > 0 ? ('±' + n.jitter + ' ms') : '-'),
				E('td', { 'class': 'td' }, liveStr),
				E('td', { 'class': 'td', 'style': 'color:#3b82f6;white-space:nowrap;' }, histStr),
				E('td', { 'class': 'td', 'style': 'white-space:nowrap;' }, [
					E('span', { 'class': 'ss-score-wrap' }, [
						E('span', { 'class': 'ss-score-bar' }, [
							E('span', { 'class': 'ss-score-fill', 'style': 'width:' + pct + '%;background:' + scCol + ';' })
						]),
						E('span', { 'style': 'color:' + scCol + ';font-weight:700;' }, scVal.toFixed(1))
					])
				]),
				E('td', { 'class': 'td' }, [
					E('button', {
						'class': 'ss-hero-btn',
						'type': 'button',
						'click': function (ev) {
							ev.stopPropagation();
							var nowSec = Math.floor(Date.now() / 1000);
							if (avoidMap[n.name] && avoidMap[n.name] > nowSec) {
								delete avoidMap[n.name];
							} else {
								avoidMap[n.name] = nowSec + 7200;
							}
							fs.write('/tmp/smartselect_avoid.json', JSON.stringify(avoidMap)).then(function () {
								ui.addNotification(null, E('p', avoidMap[n.name] ? ('已避让 ' + n.name + ' 2 小时') : ('已取消避让 ' + n.name)), 'info');
								rerenderStatusBox(running, statusObj, logText);
							}).catch(function (err) {
								ui.addNotification(null, E('p', '避让失败：' + err.message), 'danger');
							});
						}
					}, (avoidMap[n.name] && avoidMap[n.name] > Math.floor(Date.now() / 1000)) ? '取消避让' : '避让')
				])
			]));
		});

		var curScore = curNode ? Number(curNode.score || 0) : (typeof g.now_score === 'number' ? g.now_score : 0);
		var accentColor = curNode ? scoreColor(curScore) : '#94a3b8';

		var pills = [];
		if (g.locked) {
			pills.push(E('span', {
				'style': 'font-size:11px;font-weight:600;padding:1px 8px;border-radius:999px;background:rgba(168,85,247,0.14);color:#9333ea;border:1px solid rgba(168,85,247,0.32);'
			}, '锁定'));
		}
		if (g.manual) {
			pills.push(E('span', {
				'style': 'font-size:11px;font-weight:600;padding:1px 8px;border-radius:999px;background:rgba(168,85,247,0.14);color:#9333ea;border:1px solid rgba(168,85,247,0.32);'
			}, '手动优先'));
		}
		if (g.bad_streak) {
			pills.push(E('span', {
				'style': 'font-size:11px;font-weight:600;padding:1px 8px;border-radius:999px;background:rgba(245,158,11,0.16);color:#d97706;border:1px solid rgba(245,158,11,0.35);'
			}, '变差 ' + g.bad_streak + '/3'));
		}
		if (Array.isArray(g.backups) && g.backups.length > 0) {
			pills.push(E('span', {
				'style': 'font-size:11px;padding:1px 8px;border-radius:999px;background:rgba(14,165,233,0.12);color:#0284c7;border:1px solid rgba(14,165,233,0.28);'
			}, '备用 ' + g.backups.join('、')));
		}
		if (g.funnel_mode) {
			pills.push(E('span', {
				'style': 'font-size:11px;padding:1px 8px;border-radius:999px;background:rgba(59,130,246,0.12);color:#2563eb;border:1px solid rgba(59,130,246,0.22);'
			}, '海选 ' + (g.alive_nodes || 0) + '/' + (g.total_nodes || 0) + ' → 精测 ' + (g.probed_nodes || rows.length)));
		}
		if (curNode) {
			var cLossColor = curNode.loss === 0 ? '#16a34a' : (curNode.loss < 50 ? '#d97706' : '#dc2626');
			pills.push(E('span', { 'style': 'font-size:12px;color:' + cLossColor + ';' }, '丢包 ' + curNode.loss + '%'));
			pills.push(E('span', { 'style': 'font-size:12px;color:#64748b;' }, curNode.avg > 0 ? (curNode.avg + 'ms') : '超时'));
			pills.push(E('span', { 'style': 'font-size:12px;font-weight:700;color:' + accentColor + ';' }, curScore.toFixed(1) + '分'));
			buildNodeBadges(curNode, true).forEach(function (b) { pills.push(b); });
		}

		var arrowEl = E('span', {
			'style': 'display:inline-block;width:14px;font-size:11px;color:#64748b;'
		}, isOpen ? '▼' : '▶');

		var bodyEl = E('div', {
			'style': 'display:' + (isOpen ? 'block' : 'none') + ';padding:0 12px 10px 12px;border-top:1px solid rgba(148,163,184,0.18);overflow-x:auto;'
		}, [
			rows.length > 0
				? E('table', { 'class': 'table', 'style': 'margin-top:8px;' }, [
					E('tr', { 'class': 'tr table-titles' }, [
						E('th', { 'class': 'th' }, '节点名称'),
						E('th', { 'class': 'th' }, '连测丢包'),
						E('th', { 'class': 'th' }, '平均延迟'),
						E('th', { 'class': 'th' }, '分源抖动'),
						E('th', { 'class': 'th' }, '实时分'),
						E('th', { 'class': 'th' }, '本时段历史分'),
						E('th', { 'class': 'th' }, '综合决策分'),
						E('th', { 'class': 'th' }, '操作')
					])
				].concat(rows))
				: E('div', { 'style': 'color:#888;padding-top:8px;' }, '暂无节点测速数据')
		]);

		var headerBar = E('div', {
			'class': 'ss-card-head',
			'click': function () {
				var next = !openDrawers[g.name];
				openDrawers[g.name] = next;
				bodyEl.style.display = next ? 'block' : 'none';
				arrowEl.textContent = next ? '▼' : '▶';
			}
		}, [
			E('div', { 'style': 'display:flex;align-items:center;gap:8px;flex-wrap:wrap;min-width:0;' }, [
				arrowEl,
				E('span', { 'style': 'font-size:14px;font-weight:700;' }, g.name),
				E('span', { 'style': 'font-size:13px;color:#64748b;' }, '→ ' + (g.now || '-'))
			].concat(pills)),
			buildActionPill(g.action, g.error)
		]);

		cards.push(E('div', {
			'class': 'ss-card',
			'style': 'border-left:4px solid ' + accentColor + ';'
		}, [headerBar, bodyEl]));
	});

	var logBox = E('div', { 'class': 'ss-term' }, [
		E('div', { 'class': 'ss-term-bar' }, [
			E('span', { 'class': 'ss-term-dots' }, [
				E('i', { 'style': 'background:#ef4444;' }),
				E('i', { 'style': 'background:#f59e0b;' }),
				E('i', { 'style': 'background:#22c55e;' }),
				E('span', { 'style': 'margin-left:6px;font-weight:600;color:#e2e8f0;' }, '实时切换与闭环终端日志')
			]),
			E('span', { 'style': 'font-size:11px;color:#64748b;' }, '每 8 秒自动同步')
		]),
		E('div', { 'id': 'smartselect-log-pre', 'class': 'ss-term-pre' }, renderColoredLogLines(logText))
	]);

	return E('div', {}, [hero].concat(cards).concat([logBox]));
}

return view.extend({
	load: function () {
		return Promise.all([
			callServiceList('smartselect'),
			fs.read('/tmp/smartselect_status.json').catch(function () { return ''; }),
			fs.read('/tmp/smartselect.log').catch(function () { return ''; }),
			fs.read('/tmp/smartselect_groups.json').catch(function () { return ''; }),
			uci.load('smartselect').catch(function () { return null; })
		]);
	},

	render: function (data) {
		injectCoolStyles();
		var m, s, o;
		var running = isServiceRunning(data[0]);
		var statusObj = null;
		var groupsObj = null;
		try { statusObj = data[1] ? JSON.parse(data[1]) : null; } catch (e) {}
		try { groupsObj = data[3] ? JSON.parse(data[3]) : null; } catch (e) {}
		var logText = data[2] || '';

		var statusContainer = E('div', { 'id': 'smartselect-status-box', 'class': 'cbi-section', 'style': 'margin-bottom:14px;' }, [
			renderStatusPanel(running, statusObj, logText)
		]);

		poll.add(function () {
			return Promise.all([
				callServiceList('smartselect'),
				fs.read('/tmp/smartselect_status.json').catch(function () { return ''; }),
				fs.read('/tmp/smartselect.log').catch(function () { return ''; })
			]).then(function (res) {
				var r = isServiceRunning(res[0]);
				var st = null;
				try { st = res[1] ? JSON.parse(res[1]) : null; } catch (e) {}
				rerenderStatusBox(r, st, res[2] || '');
			});
		}, 8);

		var discovered = (groupsObj && Array.isArray(groupsObj.groups))
			? groupsObj.groups.filter(function (g) { return g.kind === 'node_group'; })
			: [];

		m = new form.Map('smartselect', '节点智选 v3.3.1（SmartSelect）',
			'少测、少切、手动优先：平时只盯各组当前节点，定期全组扫描保存备用；手动选的节点不因分数高被切走，连续 3 轮变差才切到可用备用。');

		s = m.section(form.NamedSection, 'global', 'main', '智选策略配置');
		s.anonymous = true;

		o = s.option(form.Flag, 'enabled', '启用节点智选');
		o.rmempty = false;

		o = s.option(form.Flag, 'learning_enabled', '启用 24 小时时段自学习',
			'开启后按每个小时段记忆各节点历史稳定度（最高占 30% 权重，实时仍占 70%）；关闭则退回纯实时打分。');
		o.default = '1';
		o.rmempty = false;

		o = s.option(form.MultiValue, 'groups', '节点组选择（已自动识别 ' + discovered.length + ' 个）',
			'点击抽屉展开勾选需要托管的纯节点手动分组（已自动过滤业务策略组），超过 10 个节点的大机场组会自动启用并发海选提速。新建手动组会自动纳入；取消勾选即不再托管（自动记入下方黑名单，守护不会再加回），勾回即恢复托管。');
		var groupItems = discovered.length > 0
			? discovered.map(function (g) { return { key: g.name, label: g.name + '（' + g.leaf_count + ' 节点）' }; })
			: ['洛杉矶手动', '硅谷手动', '香港手动', '东京手动', '新加坡手动', '悉尼手动'].map(function (n) { return { key: n, label: n }; });
		// 已去掉（黑名单里）的组不在 groups.json 里，补进勾选列表才能勾回来
		L.toArray(uci.get('smartselect', 'global', 'groups_blacklist')).forEach(function (n) {
			var name = String(n);
			if (name && !groupItems.some(function (it) { return it.key === name; }))
				groupItems.push({ key: name, label: name + '（已去掉，勾选恢复）' });
		});
		groupItems.forEach(function (it) { o.value(it.key, it.label); });

		attachDrawerMultiValue(o, groupItems);
		var groupsOpt = o;

		// 黑名单同步必须挂在 groups 自身 write 上（2026-12-27 二修）：
		// 一修挂在 groups_blacklist 的 write/remove 上，但该字段值未变更时
		// LuCI parse 不保证调用（forcewrite 外只在值变化/为空时走），
		// 真机保存后黑名单没落盘、守护 40 秒把去掉的组加回。
		// groups 勾选变更时 write 必触发，在此一并同步黑名单最可靠。
		groupsOpt.forcewrite = true;
		groupsOpt.write = function (section_id, formvalue) {
			var checked = {};
			L.toArray(formvalue).forEach(function (v) { checked[String(v)] = true; });
			uci.set('smartselect', section_id, 'groups', Object.keys(checked));
			var allKeys = groupItems.map(function (it) { return it.key; });
			var merged = [];
			L.toArray(uci.get('smartselect', section_id, 'groups_blacklist')).forEach(function (v) {
				var k = String(v);
				if (k && allKeys.indexOf(k) < 0 && merged.indexOf(k) < 0)
					merged.push(k);
			});
			allKeys.forEach(function (k) {
				if (!checked[k] && merged.indexOf(k) < 0)
					merged.push(k);
			});
			if (merged.length > 0)
				uci.set('smartselect', section_id, 'groups_blacklist', merged);
			else
				uci.unset('smartselect', section_id, 'groups_blacklist');
		};
		groupsOpt.remove = function (section_id) {
			// 全部取消勾选：groups 清空、全部记入黑名单
			groupsOpt.write(section_id, []);
			uci.unset('smartselect', section_id, 'groups');
		};

		o = s.option(form.Value, 'watch_interval', '盯当前节点间隔（秒）',
			'平时只测各组当前节点；变差（丢包 ≥ 50% 或 p90 > 800ms）连续 3 轮才启动切换，一轮正常清零，接口报错不计变差。');
		o.datatype = 'range(15,600)';
		o.default = '60';

		o = s.option(form.Value, 'scan_interval', '全组扫描间隔（秒）',
			'全组扫描只更新可用前 3 名备用节点，默认不因分数切换。');
		o.datatype = 'range(60,86400)';
		o.default = '1200';

		o = s.option(form.Value, 'manual_hold_min', '手动保护时长（分钟）',
			'0 = 手动选的节点一直保持、直到连续变差失效才换；大于 0 时保护期过后，扫描时才允许按分差与确认轮次切换。');
		o.datatype = 'range(0,10080)';
		o.default = '0';

		o = s.option(form.MultiValue, 'lock_groups', '锁定组（只监测不切换）',
			'锁定的组照常监测与更新备用，但任何情况都不自动切换。');
		groupItems.forEach(function (it) { o.value(it.key, it.label); });
		attachDrawerMultiValue(o, groupItems);

		o = s.option(form.Value, 'probes', '每轮连续测速次数',
			'至少 6 次，连续多包才能测出真实丢包率和抖动。');
		o.datatype = 'range(6,8)';
		o.default = '6';

		o = s.option(form.Value, 'switch_margin', '防抖分差阈值（分）',
			'仅手动保护期（manual_hold_min > 0）已过后的分数切换使用；变差切换不看分差。');
		o.datatype = 'range(5,50)';
		o.default = '8';

		o = s.option(form.Value, 'confirm_rounds', '连续确认轮次',
			'仅手动保护期已过后的分数切换使用，连续几次扫描确认候选更优才切换。');
		o.datatype = 'range(1,5)';
		o.default = '2';

		o = s.option(form.Value, 'backend1_url', 'OpenClash API 地址（后端1）',
			'双后端自动探测：哪个控制器活着就接哪个，切换面板不用改配置。');
		o.default = 'http://192.168.1.4:9090';

		o = s.option(form.Value, 'backend1_secret', 'OpenClash API 密钥（后端1）');
		o.password = true;

		o = s.option(form.Value, 'backend2_url', 'Open-Box API 地址（后端2）');
		o.default = 'http://127.0.0.1:9095';

		o = s.option(form.Value, 'backend2_secret', 'Open-Box API 密钥（后端2）');
		o.password = true;

		o = s.option(form.DynamicList, 'groups_blacklist', '自动识别黑名单（追加）',
			'守护每轮自动识别手动组托管（Selector+名称含手动+成员≥2），新建手动组自动纳入。默认已排除节点选择/漏网之鱼/所有-手动/自建-手动等总组。上面「节点组选择」取消勾选的组会自动记到这里，不用手填；这里也可再追加列表外不想托管的组名。学习数据按 OpenClash/Open-Box 后端隔离存放，切换不串。');

		// 节点组选择与黑名单同步（2026-12-27 修「去掉的组被守护加回」）：
		// 守护每轮按自动识别结果覆盖 groups，只改 groups 取消勾选会在约 40 秒后被加回。
		// 保存时把未勾选的组并入 groups_blacklist、勾选的从黑名单移除，守护识别时即排除。
		// 黑名单字段在表单里排在 groups 之后，它的 write 最后执行，在此合并才不会被旧值覆盖；
		// 手填的列表外组名保留，手填了已勾选组则以勾选为准移除。
		var syncBlacklistWithGroups = function (section_id, typedValue) {
			var container = document.getElementById(groupsOpt.cbid(section_id));
			var allKeys = [];
			var checked = {};
			if (container) {
				container.querySelectorAll('input[type="checkbox"]').forEach(function (cb) {
					allKeys.push(cb.value);
					if (cb.checked) checked[cb.value] = true;
				});
			}
			if (allKeys.length === 0)
				groupItems.forEach(function (it) { allKeys.push(it.key); });
			var merged = [];
			L.toArray(typedValue).forEach(function (v) {
				var k = String(v);
				if (k && allKeys.indexOf(k) < 0 && merged.indexOf(k) < 0)
					merged.push(k);
			});
			allKeys.forEach(function (k) {
				if (!checked[k] && merged.indexOf(k) < 0)
					merged.push(k);
			});
			if (merged.length > 0)
				uci.set('smartselect', section_id, 'groups_blacklist', merged);
			else
				uci.unset('smartselect', section_id, 'groups_blacklist');
		};
		o.forcewrite = true;
		o.write = function (section_id, formvalue) {
			syncBlacklistWithGroups(section_id, formvalue);
		};
		o.remove = function (section_id) {
			syncBlacklistWithGroups(section_id, []);
		};

		o = s.option(form.Value, 'test_url', '测速 URL');
		o.default = 'https://cp.cloudflare.com/generate_204';

		// 表单里改 enabled 同样要显式启停服务，理由见 syncServiceState。
		// handleSaveApply 是 LuCI view 的方法，不是 form.Map 的（m 上没有，bind 会抛 TypeError 卡住页面）
		var viewSelf = this;
		if (typeof viewSelf.handleSaveApply === 'function') {
			var origHandleSaveApply = viewSelf.handleSaveApply.bind(viewSelf);
			viewSelf.handleSaveApply = function (ev, mode) {
			return origHandleSaveApply(ev, mode).then(function () {
				uci.unload('smartselect');
				return uci.load('smartselect');
			}).then(function () {
				return syncServiceState(uci.get('smartselect', 'global', 'enabled'));
			}).catch(function (err) {
				ui.addNotification(null, E('p', '配置已保存，但服务启停同步失败：' + err.message), 'danger');
			});
			};
		}

		return m.render().then(function (formEl) {
			return E('div', {}, [statusContainer, formEl]);
		});
	}
});
