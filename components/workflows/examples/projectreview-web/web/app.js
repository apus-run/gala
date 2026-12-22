"use strict";

const $ = id => document.getElementById(id);
const ui = { actor: "expert-a", state: null, busy: false };
const phaseLabel = {
  review: "专家评审", revision: "待补交成果", completed: "评审通过",
  failed: "流程失败", cancelled: "已取消",
};
const statusLabel = {
  pending: "待运行", running: "推进中", waiting: "等待办理",
  completed: "已完成", failed: "失败", cancelled: "已取消",
};
const actionLabel = { approve: "同意", revise: "需补正", resubmit: "补交材料" };
const clock = new Intl.DateTimeFormat("zh-CN", {
  month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit",
});

function node(tag, text, classes) {
  const el = document.createElement(tag);
  if (text != null) el.textContent = text;
  if (classes) el.className = classes;
  return el;
}

async function request(path, body) {
  const opts = body === undefined
    ? { cache: "no-store" }
    : { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) };
  const response = await fetch(path, opts);
  if (!response.ok) {
    const payload = await response.json().catch(() => ({}));
    throw Object.assign(new Error(payload.error || "请求失败，请重试。"), { status: response.status });
  }
  if (response.status !== 204) return response.json();
}

function announce(message, error = false) {
  $("notice").hidden = !message;
  $("notice").textContent = message;
  $("notice").classList.toggle("error", error);
}

function busy(value) {
  ui.busy = value;
  document.querySelectorAll("main button, header button").forEach(button => {
    button.disabled = value;
  });
}

async function load() {
  ui.state = await request("/api/state?actor=" + encodeURIComponent(ui.actor));
  render();
}

function render() {
  const state = ui.state;
  $("stage").textContent = phaseLabel[state.phase] ?? state.phase;
  $("round").textContent = "第 " + state.round + " 轮";
  $("material").textContent = state.material;
  const status = $("run-status");
  status.textContent = statusLabel[state.status] ?? state.status;
  const tone = { waiting: "wait", completed: "done", failed: "fail" };
  status.className = "chip " + (tone[state.status] ?? "idle");
  $("task-count").textContent = state.tasks.length + " 项待办";
  $("queue").hidden = !state.unconsumed;
  $("queue-message").textContent = state.unconsumed + " 条办理结果已保存，等待流程读取。";
  const people = $("actors");
  people.replaceChildren();
  for (const actor of state.people) {
    const button = node("button", null, "actor");
    button.type = "button";
    button.disabled = ui.busy;
    button.setAttribute("aria-pressed", actor.id === ui.actor);
    const name = node("span", null, "actor-name");
    name.append(node("strong", actor.name));
    if (actor.pending) name.append(node("b", actor.pending));
    button.append(name, node("span", actor.role));
    button.onclick = async () => {
      if (ui.busy || ui.actor === actor.id) return;
      const old = ui.actor;
      ui.actor = actor.id;
      busy(true);
      announce("");
      try {
        await load();
      } catch (error) {
        ui.actor = old;
        announce(error.message, true);
      } finally {
        busy(false);
        $("actors").querySelector('[aria-pressed="true"]')?.focus();
      }
    };
    people.append(button);
  }
  renderTasks(state);
  renderDiagram(state.diagram, state.activity);
  renderHistory(state);
}

function empty(title, message) {
  const section = node("div", null, "empty");
  section.append(node("h3", title), node("p", message));
  return section;
}

function formLabel(text, field) {
  const label = node("label", text);
  label.append(field);
  return label;
}

function renderTasks(state) {
  const target = $("task-content");
  target.replaceChildren();
  if (!state.tasks.length) {
    target.append(state.result
      ? empty("本轮复评已通过", "通过材料：" + state.result.material + "。可在办理历史中查看完整记录。")
      : empty("当前身份暂无待办", "切换到有待办数量的身份继续办理。"));
    return;
  }
  for (const task of state.tasks) {
    const form = node("form", null, "task-form");
    const heading = node("div", null, "task-heading");
    heading.append(node("h3", task.title), node("code", task.subject_ref));
    const fields = node("div", null, "form-fields");
    const action = node("select");
    action.name = "action";
    for (const [value, label] of [["approve", "同意"], ["revise", "需补正"]]) {
      const option = node("option", label);
      option.value = value;
      action.append(option);
    }
    const material = node("input");
    material.name = "material";
    material.required = true;
    material.maxLength = 100;
    material.placeholder = "例如 material-v2";
    const comment = node("textarea");
    comment.name = "comment";
    comment.rows = 1;
    comment.maxLength = 500;
    comment.placeholder = "填写意见（可选）";
    fields.append(task.vote ? formLabel("评审意见", action) : formLabel("新材料版本", material));
    fields.append(formLabel("办理备注", comment));

    const actions = node("div", null, "form-actions");
    const submit = node("button", task.vote ? "提交评审" : "提交新材料", "button primary");
    submit.type = "submit";
    submit.disabled = ui.busy;
    actions.append(submit);
    if (task.deadline_at) {
      actions.append(node("small", "截止 " + clock.format(new Date(task.deadline_at))));
    }
    form.append(heading, fields, actions);

    form.onsubmit = async event => {
      event.preventDefault();
      if (ui.busy) return;
      const input = {
        run_id: state.run_id, actor_id: ui.actor, task_id: task.id,
        action: task.vote ? action.value : "resubmit",
        comment: comment.value.trim(), material: task.vote ? "" : material.value.trim(),
        // Each task accepts one decision. The same key also survives reloads.
        request_id: "demo/" + task.id,
      };
      busy(true);
      announce("");
      try {
        await request("/api/decisions", input);
        await load();
        announce("办理已提交，流程状态和历史已更新。");
      } catch (error) {
        if (error.status === 503) await load().catch(() => {});
        announce(error.message, true);
      } finally {
        busy(false);
      }
    };
    target.append(form);
  }
}

function renderHistory(state) {
  const target = $("history-content");
  target.replaceChildren();
  $("history-count").textContent = state.history.length + " 条记录";
  if (!state.history.length) {
    target.append(empty("还没有办理记录", "提交第一条评审意见后，办理事实会出现在这里。"));
    return;
  }
  const names = new Map(state.people.map(person => [person.id, person.name]));
  const table = node("table");
  table.setAttribute("aria-label", "办理历史");
  const head = table.createTHead().insertRow();
  for (const label of ["轮次", "办理人", "办理结果", "材料版本", "时间", "备注"]) {
    const cell = node("th", label);
    cell.scope = "col";
    head.append(cell);
  }
  const body = table.createTBody();
  for (const item of [...state.history].reverse()) {
    const row = body.insertRow();
    row.insertCell().textContent = "第 " + item.round + " 轮";
    row.insertCell().textContent = names.get(item.actor_id) ?? item.actor_id;
    row.insertCell().append(node("span", actionLabel[item.action] ?? item.action, "chip " + (item.action === "revise" ? "wait" : "done")));
    row.insertCell().append(node("code", item.material, "mono"));
    row.insertCell().textContent = clock.format(new Date(item.submitted_at));
    row.insertCell().textContent = item.comment || "—";
  }
  target.append(table);
}

function svg(tag, attrs, text) {
  const el = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [key, value] of Object.entries(attrs)) el.setAttribute(key, value);
  if (text != null) el.textContent = text;
  return el;
}

function renderDiagram(diagram, activity) {
  const target = $("diagram");
  target.replaceChildren();
  const defs = svg("defs", {});
  const marker = svg("marker", { id: "arrow", viewBox: "0 0 10 10", refX: 8, refY: 5, markerWidth: 6, markerHeight: 6, orient: "auto" });
  marker.append(svg("path", { d: "M0 0 L10 5 L0 10 z", fill: "#82978a" }));
  defs.append(marker);
  target.append(defs);

  const layout = { start: [88, 81], panel: [260, 81], end: [432, 81], revision: [260, 197] };
  const routes = {
    submitted: ["M 150 81 H 196"],
    approved: ["M 322 81 H 368", 345, 67],
    revise: ["M 237 108 V 169", 203, 142],
    resubmit: ["M 283 170 V 109", 320, 142],
  };
  for (const edge of diagram.edges) {
    const route = routes[edge.id];
    if (!route) continue;
    target.append(svg("path", { d: route[0], class: "connector", "marker-end": "url(#arrow)" }));
    if (edge.label && route.length === 3) {
      target.append(svg("text", { x: route[1], y: route[2], "text-anchor": "middle", class: "edge-text" }, edge.label));
    }
  }
  for (const n of diagram.nodes) {
    const at = layout[n.id];
    if (!at) continue;
    const entries = activity.filter(entry => entry.node_id === n.id);
    const latest = entries.at(-1);
    const completed = entries.filter(entry => entry.status === "completed").length;
    let mode = "idle", note = "未到达";
    if (latest?.status === "waiting") {
      mode = "wait";
      note = completed ? "等待办理 · 累计 " + completed + " 条" : "等待办理";
    } else if (latest?.status === "failed" || latest?.status === "timed_out") {
      mode = "failed";
      note = latest.status === "timed_out" ? "等待超时" : "执行失败";
    } else if (completed || n.kind === "start") {
      mode = "done";
      note = n.id === "panel" ? "累计收取 " + completed + " 份意见" : "已完成";
    }
    const group = svg("g", { transform: "translate(" + at.join(" ") + ")", class: "node-" + mode, "data-node": n.id, "data-state": mode });
    group.append(svg("rect", { x: -62, y: -27, width: 124, height: 54, rx: 9, class: "node-box" }));
    group.append(svg("text", { x: 0, y: -3, "text-anchor": "middle" }, n.label));
    group.append(svg("text", { x: 0, y: 15, "text-anchor": "middle", class: "node-note" }, note));
    target.append(group);
  }
}

$("advance").onclick = async () => {
  if (ui.busy || !ui.state?.unconsumed) return;
  busy(true);
  announce("");
  try {
    await request("/api/advance", { run_id: ui.state.run_id });
    await load();
  } catch (error) {
    announce(error.message, true);
  } finally {
    busy(false);
  }
};

$("reset").onclick = async () => {
  if (ui.busy || !window.confirm("重置后会放弃当前演示记录。继续重置？")) return;
  busy(true);
  try {
    await request("/api/reset", {});
    ui.actor = "expert-a";
    await load();
    announce("新的评审实例已启动。");
  } catch (error) {
    announce(error.message, true);
  } finally {
    busy(false);
  }
};

busy(true);
load().catch(error => announce(error.message, true)).finally(() => busy(false));
