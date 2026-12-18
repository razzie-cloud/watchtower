"use strict";
function theme() {
  document.documentElement.dataset.theme = matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}
theme();
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", theme);
const root = () => document.querySelector("#watchtower-app");
const t = source => JSON.parse(root().dataset.messages)[source] || source;
const dirty = () => root()?.dataset.dirty === "yes";
const edit = () => {
  root().dataset.dirty = "yes";
  root().querySelector("#result")?.replaceChildren();
};
let currentURL=location.href, currentHistory=history.state;
function remember() {
  currentURL=location.href;
  currentHistory=history.state;
}
document.addEventListener("htmx:afterSettle",remember);
window.addEventListener("popstate",e=>{
  if (dirty() && !confirm(t("Discard unsaved changes?"))) {
    e.stopImmediatePropagation();
    history.pushState(currentHistory,"",currentURL);
  }
},true);
window.addEventListener("beforeunload", e => {
  if (dirty()) {e.preventDefault(); e.returnValue = "";}
});
document.addEventListener("htmx:confirm", e => {
  if (dirty() && !confirm(t("Discard unsaved changes?"))) e.preventDefault();
});
document.addEventListener("htmx:beforeSwap", e => {
  if (e.detail.xhr.status>=400) {
    e.detail.shouldSwap=false;
    const feedback=root().querySelector("#feedback");
    feedback.hidden=false;
    feedback.textContent=t("Request failed. Try again.");
    return;
  }
  if (e.detail.shouldSwap && !e.detail.serverResponse.includes('id="watchtower-app"')) {
    e.detail.shouldSwap = false;
    location.reload();
  }
});
function element(tag, text) {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = text;
  return node;
}
function download(text) {
  const url = URL.createObjectURL(new Blob([text], {type:"application/json"}));
  const link = element("a");
  link.download = "watchtower.json";
  link.href = url;
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}
function formatTime(value) {
  return new Intl.DateTimeFormat(document.documentElement.lang, {dateStyle:"medium",timeStyle:"short"}).format(new Date(value));
}
function init() {
  const app = root();
  if (!app || app.dataset.ready) return;
  remember();
  document.title=app.querySelector("h1").textContent+" · Watchtower · Razzie Cloud";
  app.querySelectorAll("time[data-local-time]").forEach(node => node.textContent = formatTime(node.dateTime));
  const m = JSON.parse(app.dataset.state);
  const base = "/monitors" + (m.Revision ? "/" + m.ID : "");
  const form = app.querySelector("#editor");
  const field = name => form.elements.namedItem(name);
  const dialog = app.querySelector("#telegram-dialog");
  const feedback = () => app.querySelector(dialog?.open ? "#telegram-feedback" : "#feedback");
  const path = app.querySelector("#path");
  function error(message) {
    const alert = feedback();
    alert.hidden = false;
    alert.textContent = message;
    alert.scrollIntoView({block:"nearest"});
  }
  async function send(url, method, data, success, confirmChange) {
    if (app.hasAttribute("aria-busy")) return;
    app.setAttribute("aria-busy","true");
    feedback().hidden = true;
    if(form) form.inert = true;
    try {
      const response = await fetch(url,{method,headers:{"Content-Type":"application/json"},body:JSON.stringify(data),redirect:"error"});
      const result = await response.json();
      if (!app.isConnected) return;
      if (!response.ok) {
        if (result.confirm && confirmChange) return setTimeout(confirmChange,0);
        const message = result.error || t("Request failed. Try again.");
        error(result.retryAt ? message + " " + t("Next available time · {time}").replace("{time}",formatTime(result.retryAt)) : message);
        if (result.run) inspect(result.run);
        return;
      }
      success(result,response);
    } catch { if (app.isConnected) error(t("Request failed. Try again.")); }
    finally {app.removeAttribute("aria-busy");if(form) form.inert=false;}
  }
  function navigate(url) {
    app.dataset.dirty = "";
    htmx.ajax("GET",url,{target:app,swap:"outerHTML"});
  }
  const telegram = app.querySelector("#telegram");
  if (telegram) {
    if (dialog) {
      app.querySelector("#telegram-open").onclick = () => {
        dialog.showModal();
        const code = telegram.querySelector("#telegram-code");
        if (!code) return;
        if (telegram.querySelector("#telegram-confirm").hidden) telegram.querySelector("[data-telegram=connect]").click();
        else code.focus();
      };
      telegram.querySelector("#telegram-close").onclick = () => dialog.close();
    }
    const settings = {Revision:Number(telegram.dataset.revision),Generation:telegram.dataset.generation};
    const toggle = telegram.querySelector("#telegram-rule");
    if (toggle) {
      toggle.oninput = e => e.stopPropagation();
      toggle.onchange = async () => {
        const Enabled = toggle.checked;
        toggle.checked = !Enabled;
        if (Enabled && !confirm(t("Send this monitor’s name and messages, including selected values, to Telegram?"))) return;
        await send("/telegram/rule","POST",{...settings,Monitor:m.ID,MonitorRevision:m.Revision,Enabled},()=>toggle.checked=Enabled);
      };
    }
    telegram.querySelectorAll("[data-telegram]").forEach(button=>button.onclick=()=>{
      let action = button.dataset.telegram;
      const data = {...settings};
      if (action==="remove") {
        if (!confirm(t("Remove the bot and disconnect all users?"))) return;
        action="configure";
        data.Confirm=true;
      } else if (action==="configure") {
        const token=telegram.querySelector("#telegram-token");
        data.Token=token.value.trim();
        token.value="";
        if (!data.Token) return error(t("Enter the BotFather token."));
      } else if (action==="confirm") {
        const code=telegram.querySelector("#telegram-code");
        data.Code=code.value.trim();
        code.value="";
      } else if (action==="disconnect" && !confirm(t("Disconnect and discard queued messages? Sent or in-flight messages may remain."))) return;
      const done = result=>{
        if (action==="connect") {
          telegram.querySelector("#telegram-link").href=result.Link;
          const command=telegram.querySelector("#telegram-command");
          command.value=result.Command;
          command.onclick=()=>command.select();
          telegram.querySelector("#telegram-start").hidden=false;
          telegram.querySelector("#telegram-confirm").hidden=false;
          telegram.querySelector("[data-telegram=confirm]").hidden=false;
          telegram.querySelector("#telegram-code").value="";
          if (dialog.open) telegram.querySelector("#telegram-link").focus();
        } else if (action==="test") {
          button.textContent=t("Test message queued");
          button.disabled=true;
        } else navigate(location.href);
      };
      send("/telegram/"+action,"POST",data,done,()=>{
        if (confirm(t("Replace the bot and disconnect all users?"))) {
          send("/telegram/configure","POST",{...data,Confirm:true},done);
        }
      });
    });
  }
  const filters = app.querySelector("#filters");
  const remove = app.querySelector("#delete-matches");
  if (remove) {
    const page = app.querySelector("#inbox-page");
    filters.oninput = () => {
      remove.disabled = true;
      if (page) page.disabled = true;
    };
    if (page) page.onchange = () => {
      const url = new URL(location.href);
      url.searchParams.set("page", page.value);
      navigate(url.href);
    };
    remove.onclick = () => {
      const IDs = remove.dataset.ids.split(",");
      if (!confirm(t("Permanently delete all matching notifications across all pages?").concat("\n", t("Matches"), " · ", IDs.length))) return;
      send("/notifications","DELETE",{IDs,Confirm:true},() => {
        const url = new URL(location.href);
        url.searchParams.delete("page");
        navigate(url.href);
      });
    };
  }
  const confirms = {
    delete:t("Delete this monitor, history and inbox items?"),
    "clear-history":t("Clear history and discard pending delivery retries? The baseline is kept."),
    "reset-baseline":t("Reset the baseline? The next successful observation will set it again.")
  };
  app.querySelectorAll("[data-action]").forEach(button => button.onclick = () => {
    const op = button.dataset.action;
    if (dirty() && op !== "delete") return error(t("Save the draft before using the saved monitor."));
    if (confirms[op] && !confirm(confirms[op])) return;
    const card = button.closest(".card");
    const id = card?.dataset.id || m.ID;
    const data = {Revision:Number(card?.dataset.revision || m.Revision),Confirm:!!confirms[op]};
    const endpoint = op==="read" ? "/notifications/"+id+"/read" : "/monitors/"+id+(op==="delete"?"":"/"+op);
    if (op==="runs") data.Request = button.dataset.request ||= crypto.randomUUID();
    send(endpoint,op==="delete"?"DELETE":"POST",data,(_,response) => {
      navigate(response.headers.get("Location") || (op==="delete"?"/monitors":location.href));
    });
  });
  app.querySelectorAll("[data-download]").forEach(b=>b.onclick=()=>download(b.previousElementSibling.textContent));
  function add(part,focus=true) {
    const index = part.Index != null;
    const row = element("div");
    row.className="path-part";
    const label=element("label",index?t("Array index"):t("Object key"));
    const line=element("div");
    line.className="row";
    const input=element("input");
    input.value=index?part.Index:part.Key;
    if(index) {input.type="number";input.min="0";input.max="19999";}
    else input.maxLength=256;
    input.id=crypto.randomUUID();
    label.htmlFor=input.id;
    line.append(input);
    row.append(label,line);
    for(const [text,title,action] of [
      ["↑",t("Move up"),()=>row.previousElementSibling?.before(row)],
      ["↓",t("Move down"),()=>row.nextElementSibling?.after(row)],
      ["×",t("Remove"),()=>row.remove()]
    ]) {
      const b=element("button",text);
      b.className="secondary outline";
      b.type="button";
      b.setAttribute("aria-label",title);
      b.onclick=e=>{e.preventDefault();action();edit();if(b.isConnected)b.focus();};
      line.append(b);
    }
    path.append(row);
    if(focus){edit();input.focus();}
  }
  function inspect(run) {
    const result=app.querySelector("#result");
    result.replaceChildren();
    if (run.Output) {
      result.append(element("strong",t(run.Type)),element("pre",run.Output));
      const save=element("button",t("Download JSON"));
      save.className="secondary outline";
      save.onclick=()=>download(run.Output);
      result.append(save);
      result.append(element("p",run.Notify?t("Would notify"):t("Would not notify")));
      if (run.HasPrevious && run.Steps.some(s=>s.Kind==="compare")) result.append(element("p",run.Changed?t("Changed"):t("Unchanged")));
      const value=JSON.parse(run.Output);
      if (value && typeof value==="object" && Object.keys(value).length) {
        const picker=element("select");
        picker.setAttribute("aria-label",t("Select a child"));
        picker.append(new Option(t("Select a child"),""));
        Object.keys(value).slice(0,200).forEach(key=>picker.append(new Option(key,key)));
        picker.onchange=()=>{if(picker.selectedIndex>0){add(Array.isArray(value)?{Index:Number(picker.value)}:{Key:picker.value});picker.remove();}};
        result.append(picker);
      }
    }
    for (const step of run.Steps || []) result.append(element("div",t(step.Kind)+" · "+step.Micros+" µs · "+step.Bytes+" B"));
    result.scrollIntoView({block:"nearest"});
  }
  if(form) {
    const steps = m.Steps || [];
    const step = kind => steps.find(s=>s.Kind===kind);
    const ids = new Map(steps.map(s=>[s.Kind,s.ID]));
    function make(Kind,config={}) {
      if (!ids.has(Kind)) ids.set(Kind,crypto.randomUUID());
      return {Kind,ID:ids.get(Kind),Version:1,...config};
    }
    field("url").value=step("fetch")?.URL || "";
    field("accept").value=step("fetch")?.Accept || "application/json";
    field("rule").value=step("condition")?.Rule || (!steps.length?"changed":step("compare")?"none":"extract");
    field("message").value=step("notify")?.Message || "";
    field("value").value=step("condition")?.Value || "";
    for(const part of step("select")?.Path||[])add(part,false);
    app.querySelector("#add-key").onclick=()=>add({Key:""});
    app.querySelector("#add-index").onclick=()=>add({Index:0});
    function threshold(){return ["above","below","equals"].includes(field("rule").value);}
    field("project").checked=!!step("project");
    field("property").value=step("project")?.Path?.[0]?.Key || "";
    const frequency = field("frequency");
    const budget = app.querySelector("#schedule-budget");
    function update(){
      if (frequency) {
        const minutes = Number(frequency.value);
        const total = Number(budget.dataset.otherCost) + (minutes ? 1440/minutes : 0);
        const checks = new Intl.NumberFormat(document.documentElement.lang,{maximumFractionDigits:2}).format(total/24);
        budget.textContent = t("Scheduled checks per hour · {used} of 48").replace("{used}",checks);
      }
      app.querySelector("#property").hidden=!field("project").checked;
      app.querySelector("#notification-message").hidden=!threshold() && field("rule").value!=="changed";
      if (telegram) {
        telegram.hidden=app.querySelector("#notification-message").hidden;
        telegram.querySelector("#telegram-rule").disabled=dirty();
      }
      app.querySelector("#threshold").hidden=!threshold();
      app.querySelector("#first").hidden=threshold();
    }
    update();
    form.oninput=()=>{edit();update();};
    function draft(){
      const Path=Array.from(path.querySelectorAll("input"),i=>i.type==="number"?{Index:i.valueAsNumber}:{Key:i.value});
      const Steps=[make("fetch",{URL:field("url").value,Accept:field("accept").value}),make("parse"),make("select",{Path:Path.length || Array.isArray(step("select")?.Path) ? Path : null})];
      if(field("project").checked) Steps.push(make("project",{Path:[{Key:field("property").value}]}));
      const Rule=field("rule").value;
      if(Rule!=="extract")Steps.push(make("compare"));
      if(Rule==="changed"||threshold())Steps.push(make("condition",{Rule,Value:threshold()?field("value").value:""}),make("notify",{Message:field("message").value}));
      return {Name:field("name").value,Days:field("days").valueAsNumber,Previews:field("previews").checked,Revision:m.Revision,Frequency:frequency ? Number(frequency.value) : undefined,Steps};
    }
    form.onsubmit=e=>{
      e.preventDefault();
      send(base,m.Revision?"PATCH":"POST",draft(),v=>navigate("/monitors/"+v.id));
    };
    app.querySelector("#test").onclick=()=>send(base+"/test","POST",draft(),inspect);
  }
  window.initWatchtowerConnections?.(app,m,send,navigate,error);
  app.dataset.ready="yes";
}
document.addEventListener("htmx:afterSwap",()=>{init();root()?.focus();});
document.addEventListener("htmx:historyRestore",init);
init();
