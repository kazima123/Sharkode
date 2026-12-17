const panel = document.querySelector("main");
// Preserve the selected group after settings forms redirect or the host refreshes.
const tabs = document.querySelectorAll('.segments input[name="tab"]');
for (const tab of tabs) {
  if (tab.value === location.hash.slice(1)) tab.checked = true;
  tab.addEventListener("change", () => {
    if (tab.checked) history.replaceState(null, "", "#" + tab.value);
  });
}
let nextCheck=0;
async function syncPanel() {
  try {
    const res = await fetch(location.pathname + "/revision", {cache:"no-store"});
    if (!res.ok) return;
    const state = await res.json();
    if(document.querySelector("#release-notice button:disabled"))return;
    const privacy = document.querySelector("#privacy-keys");
    const privacyChanged = privacy && state.privacy && (
      privacy.dataset.active !== String(state.privacy.Active) ||
      document.querySelector('button[value="privacy"]').getAttribute("aria-checked") !== String(state.privacy.Allowed)
    );
    const secureService = document.querySelector("#secure-service");
    const secureServiceChanged = secureService && secureService.dataset.state !== state.secureService;
    if (privacyChanged || secureServiceChanged || Number(panel.dataset.revision) !== state.revision) {
      if (state.bound && panel.dataset.bound === "no") location.replace(location.pathname);
      else location.reload();
      return;
    }
    if(panel.dataset.bound==="yes" && new URLSearchParams(location.search).get("page")==="code" && panel.querySelector(".qr") && Date.now()>=nextCheck){
      nextCheck=Date.now()+20000;
      await fetch(location.pathname,{method:"POST",body:new URLSearchParams({action:"check-code"})});
    }
    const indicator = panel.querySelector(".presence");
    indicator.textContent = state.status;
    indicator.dataset.tone = state.tone;
  } finally { setTimeout(() => syncPanel().catch(() => {}), 1500); }
}
setTimeout(() => syncPanel().catch(() => {}), 1500);
document.addEventListener("keydown", e => {
  if (e.key === "Escape" && new URLSearchParams(location.search).get("page") === "code") location.href = location.pathname;
});

const updateCopy=({
 "zh-Hans":["更新并重启","稍后","检查并下载所需文件，完成后将重启 Sharkode，远程连接会短暂中断。","正在下载并校验…","正在重启…","未能完成更新。请检查网络和安装目录的写入权限，或下载完整包。","下载完整包"],
 "zh-Hant":["更新並重新啟動","稍後","下載所需檔案後會重新啟動 Sharkode，遠端連線將短暫中斷。","正在下載並驗證…","正在重新啟動…","更新失敗，請檢查網路及資料夾寫入權限。","下載完整套件"],
 ja:["更新して再起動","あとで","必要なファイルを取得後、Sharkode が再起動し、接続が一時的に切れます。","ダウンロードと検証中…","再起動中…","ネットワークとフォルダの書き込み権限を確認してください。","完全版をダウンロード"],
 ko:["업데이트 및 재시작","나중에","필요한 파일을 받은 후 앱이 재시작되며 연결이 잠시 끊깁니다.","다운로드 및 확인 중…","재시작 중…","네트워크 및 폴더 쓰기 권한을 확인하세요.","전체 파일 다운로드"],
 es:["Actualizar y reiniciar","Más tarde","Al terminar la descarga, Sharkode se reiniciará y la conexión se interrumpirá brevemente.","Descargando y verificando…","Reiniciando…","Comprueba la red y los permisos de escritura.","Descargar ZIP completo"]
})[document.documentElement.lang]||["Update and restart","Later","Sharkode will restart after downloading the required files. Remote access will pause briefly.","Downloading and verifying…","Restarting…","Check your network and folder permissions, or download the full ZIP.","Download full ZIP"];
async function latestRelease(){
 const r=await fetch(location.pathname+"/published-release",{cache:"no-store"});
 if(!r.ok)throw Error();
 return r.json();
}
function offerUpdate(n,notes="",required=false){
 if(document.getElementById("release-notice"))return;
 const dlg=document.createElement("dialog");dlg.id="release-notice";dlg.dataset.required=String(required);dlg.dataset.build=String(n.build);
 const add=tag=>dlg.appendChild(document.createElement(tag));
 add("h3").textContent="Sharkode "+n.version+" ("+n.build+")";
 if(notes)add("p").textContent=notes;
 const status=add("p");status.setAttribute("role","status");status.textContent=updateCopy[2];
 const progress=add("progress");progress.max=100;progress.hidden=true;
 const file=add("a");file.href=n.url;file.target="_blank";file.rel="noopener";file.textContent=updateCopy[6];file.hidden=true;
 const actions=add("footer"),later=document.createElement("button"),go=document.createElement("button");
 later.textContent=updateCopy[1];go.textContent=updateCopy[0];if(!required)actions.append(later);actions.append(go);
 later.onclick=()=>dlg.close();
 dlg.oncancel=e=>{if(required||go.disabled)e.preventDefault()};
 dlg.onclose=()=>{dlg.remove();if(!required)localStorage.setItem("sharkode.release."+n.build,"1")};
 go.onclick=async()=>{
  go.disabled=later.disabled=true;file.hidden=true;status.textContent=updateCopy[3];
  progress.hidden=false;progress.removeAttribute("value");
  try{
   const r=await fetch(location.pathname+(n.packaged?"":"/install-release"),{
    method:"POST",body:new URLSearchParams(n.packaged?{action:"open-update"}:{build:n.build})});
   if(!r.ok)throw Error();
   if(n.packaged){if(!required)dlg.close();else{go.disabled=false;progress.hidden=true;status.textContent=updateCopy[2]}return}
   const reader=r.body.getReader(),decoder=new TextDecoder();
   let buffer="";
   for(;;){
    const {value,done}=await reader.read();
    if(done)throw Error();
    buffer+=decoder.decode(value,{stream:true});
    const lines=buffer.split("\n");buffer=lines.pop();
    for(const line of lines){
     if(line==="restart"){status.textContent=updateCopy[4];return}
     if(line==="error")throw Error();
     if(Number(line)>0)progress.value=Number(line);
    }
   }
  }catch{
   progress.hidden=true;go.disabled=later.disabled=false;status.textContent=updateCopy[5];file.hidden=false;
  }
 };
 document.body.append(dlg);dlg.showModal();
}
async function releaseCheck(){
 try{
  if(document.hidden)return;
  const r=await fetch(location.pathname+"/update-notice",{cache:"no-store"});
  if(r.status!==200&&r.status!==204)return;
  const notice=r.status===200?await r.json():null;
  const current=document.getElementById("release-notice");
  if(current){
   if(current.querySelector("footer button:disabled"))return;
   if(!notice?.required&&current.dataset.required!=="true")return;
   if(notice?.required&&current.dataset.required==="true"&&Number(current.dataset.build)>=notice.minimumBuild)return;
   current.close();current.remove();
  }
  if(!notice||(!notice.required&&localStorage.getItem("sharkode.release."+notice.build)))return;
  const n=await latestRelease();
  if(n.available&&(notice.required?n.build>=notice.minimumBuild:n.build===notice.build))offerUpdate(n,notice.notes,notice.required);
 }catch{}
}
releaseCheck();setInterval(releaseCheck,90000);document.addEventListener("visibilitychange",releaseCheck);
const manual=document.querySelector("#manual-update");
if(manual)manual.onclick=async()=>{
 const result=document.querySelector("#update-result");
 manual.disabled=true;result.textContent="…";
 try{
  const n=await latestRelease();
  result.textContent=n.available?"":manual.dataset.current;
  if(n.available)offerUpdate(n);
 }catch{result.textContent=manual.dataset.error}finally{manual.disabled=false}
};
const vpn = document.querySelector("#vpn");
if (vpn) {
  const rules = vpn.querySelector("#vpn-rules"), copy = vpn.querySelector("#vpn-copy");
  const test = vpn.querySelector("#vpn-test"), result = vpn.querySelector("#vpn-result");
  async function readVPN(suffix) {
    const response = await fetch(location.pathname + "/vpn" + suffix, {cache:"no-store"});
    if (!response.ok) throw Error();
    return response.json();
  }
  vpn.addEventListener("toggle", async () => {
    if (!vpn.open) return;
    copy.disabled = true;
    try {
      const data = await readVPN("");
      rules.textContent = data.rules;
      vpn.querySelector("#vpn-exe").textContent = data.application;
      copy.disabled = false;
    } catch { result.textContent = "无法读取直连规则，请重新展开。"; }
  });
  copy.onclick = async () => {
    try { await navigator.clipboard.writeText(rules.textContent); result.textContent = "已复制直连规则"; }
    catch { result.textContent = "请选中上方规则并手动复制。"; }
  };
  test.onclick = async () => {
    test.disabled = true;
    result.textContent = "测试中…";
    try {
      const data = await readVPN("?test=1");
      result.textContent = (data.ok ? "服务器可达" : "服务器检查失败") + " · 近 15 秒：" + data.path;
    } catch { result.textContent = "无法完成连接测试"; }
    finally { test.disabled = false; }
  };
}
