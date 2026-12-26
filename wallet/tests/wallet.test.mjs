import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { createHash } from "node:crypto";

const read=path=>readFileSync(new URL(path,import.meta.url),"utf8");
const old=name=>new URL("../../sites/app/wallet/"+name,import.meta.url);
const html=read("../web/index.html");
const moduleText=html.split('<script type="module">')[1].split("</script>")[0];
const version="sha256-"+createHash("sha256").update(moduleText).digest("base64");
const A="dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqfymn3t";
const B="dendra19rl4cm2hmr8afy4kldpxz3fka4jguq0ax8k3fr";
const txBytes=Uint8Array.of(12,34,56);
const hash=createHash("sha256").update(txBytes).digest("hex").toUpperCase();
const tick=()=>new Promise(resolve=>setImmediate(resolve));

class Element {
  value="";
  text="";
  children=[];
  get textContent(){ return this.text+this.children.map(x=>typeof x==="string" ? x : x.textContent).join(""); }
  set textContent(x){ this.text=String(x); this.children=[]; }
  listeners={};
  classes=new Set();
  classList={
    add:(...xs)=>xs.forEach(x=>this.classes.add(x)),
    remove:(...xs)=>xs.forEach(x=>this.classes.delete(x)),
    toggle:(x,on)=>on ? this.classes.add(x) : this.classes.delete(x)
  };
  addEventListener(type,fn){ (this.listeners[type]??=[]).push(fn); }
  emit(type){ this.listeners[type]?.forEach(fn=>fn({})); }
  append(...x){ this.children.push(...x); }
  appendChild(x){ this.append(x); }
  replaceChildren(...x){ this.text=""; this.children=x; }
  get childElementCount(){ return this.children.length; }
  getContext(){ return {fillRect(){}}; }
  setAttribute(){}
  focus(){}
  remove(){}
}

// bundle: the library the page really loads, whose client signs and encodes; only the network is replaced.
async function setup(storage,tab,bundle,{words,origin}={}){
  const nodes=Object.create(null);
  for(const [attrs,id] of html.matchAll(/<[^<>]*?\bid="([^"]+)"[^<>]*>/gim)){
    assert.ok(!nodes[id],"duplicate "+id);
    const el=nodes[id]=new Element();
    el.value=attrs.match(/value="([^"]+)"/)?.[1] || "";
    el.hidden=/\shidden(?:\s|>)/.test(attrs);
    if(attrs.includes("hidden")) el.classList.add("hidden");
  }
  nodes.netSelect.value="mainnet";
  nodes.activityFilter.value="all";
  const win=new Element();
  win.localStorage=storage;
  if(origin) win.location={origin};
  win.sessionStorage=tab;
  const document={getElementById:id=>nodes[id],querySelector:()=>null,baseURI:"https://wallet.example.org/",
    scripts:[{type:"module",src:"",textContent:moduleText}],
    createElement:()=>new Element(),body:new Element()};
  const state={funds:"2000000",fee:"250",chain:"dendra",accountNumber:7,sequence:1,broadcasts:0,signs:0,posts:0,account:A,
    response:{code:0,height:70,transactionHash:hash},requests:[],copies:[]};
  const source={
    getAccounts:async()=>[{address:state.account}],
    async signDirect(_,doc){
      state.signs++;
      if(state.reject) throw new Error("Rejected");
      if(state.prompt) await state.prompt();
      if(state.changeFee) doc.authInfoBytes[0]++;
      return {signed:doc};
    }
  };
  const chain={
    getChainId:async()=>state.chain,
    getBlock:async()=>{ if(!state.time) throw new Error("no block"); return {header:{time:new Date(state.time*1000).toISOString().replace(".000Z",".123456789Z")}}; },
    getAccount:async()=>null,
    getBalance:async()=>({denom:"udndr",amount:await state.funds}),
    getTx:async()=>state.inclusion,
    getSequence:async()=>({accountNumber:state.accountNumber,sequence:state.sequence}),
    disconnect(){}
  };
  const library={
    messagesOf:()=>state.last.msgs,grantable:[],     // this library signs and reads nothing: the tests that need it load the real one
    DirectSecp256k1HdWallet:{fromMnemonic:async()=>source,generate:async()=>state.generation},
    GasPrice:{fromString:s=>s},
    StargateClient:{connect:async()=>chain},
    SigningStargateClient:{connectWithSigner:async(_,signer)=>({
      ...chain,
      calculateFeeForTransaction:async()=>({amount:[{denom:"udndr",amount:state.fee}],gas:"100000"}),
      async signAndBroadcast(from,msgs,fee,memo){
        state.last={from,msgs,fee,memo};
        await this.getSequence(from);
        await signer.signDirect(from,{chainId:state.chain,accountNumber:1n,
          bodyBytes:Uint8Array.of(1),authInfoBytes:Uint8Array.of(2)});
        return this.broadcastTx(txBytes);
      },
      async broadcastTx(){
        state.broadcasts++;
        if(state.error) throw state.error;
        return state.response;
      }
    })}
  };
  if(words) library.DirectSecp256k1HdWallet=bundle.DirectSecp256k1HdWallet;
  if(bundle) Object.assign(library,{registry:bundle.registry,aminoTypes:bundle.aminoTypes,GasPrice:bundle.GasPrice,
    messagesOf:bundle.messagesOf,grantable:bundle.grantable,
    SigningStargateClient:{connectWithSigner:async(_,signer,options)=>{
      const client=await bundle.SigningStargateClient.offline(signer,options);
      return Object.assign(client,chain,{
        async calculateFeeForTransaction(_,msgs,memo,margin){
          for(const msg of msgs) client.registry.encodeAsAny(msg);     // the simulation encodes them first
          return {amount:[{denom:"udndr",amount:state.fee}],
            gas:state.simulated ? String(Math.ceil(state.simulated*(margin==="auto" ? client.defaultGasMultiplier : margin))) : state.gas};
        },
        async broadcastTx(bytes){
          state.sent.push(bytes);
          if(state.error) throw state.error;
          return {code:0,height:70,transactionHash:createHash("sha256").update(bytes).digest("hex").toUpperCase()};
        }
      });
    }}});
  const fetch=async(url,params)=>{
    if(params?.method==="POST") state.posts++;
    if(url==="https://wallet.example.org/version.json") return {ok:true,text:async()=>state.version ?? JSON.stringify({script:version})};
    const json=async()=>{
      if(url.startsWith("./chain-registry/")) return JSON.parse(read("../web/"+url));
      if(url.endsWith("/status")) return {result:{node_info:{network:state.chain}}};
      if(url.endsWith("/node_info")) return {default_node_info:{network:state.chain}};
      if(url.includes("/txs?")) return {tx_responses:[],total:"0"};
      throw new Error("No fixture");
    };
    if(state.searchStatus && url.includes("/txs?")) return {ok:false,status:state.searchStatus,json};
    return {ok:true,json};
  };
  const provider={
    getChainInfosWithoutEndpoints:async()=>state.known ? [{chainId:"dendra"}] : [],
    experimentalSuggestChain:async c=>state.requests.push("add "+c.chainId),
    enable:async id=>{ state.requests.push("enable "+id); if(state.locked) throw new Error(); },
    getOfflineSigner:()=>source
  };
  const env={document,window:win,addEventListener:win.addEventListener.bind(win),fetch,
    setTimeout:()=>{},setInterval:()=>{},clearInterval:()=>{},navigator:{clipboard:{writeText:async text=>state.copies.push(text)}},
    load:async name=>name.includes("cosmjs") ? library : {}};
  const AsyncFunction=Object.getPrototypeOf(async()=>{}).constructor;
  const run=new AsyncFunction(...Object.keys(env),'"use strict";\n'+moduleText.replaceAll("await import(","await load(")+
    "\nreturn {validAddress,toMicro,toDisplay,addressQR,activityReader,transferRows,refreshBalance,openWallet,message,send,forms,"+
    "sealVault,openVault,holdVault,checkMessages:typeof checkMessages==='function' ? checkMessages : undefined,checkedSigner};");
  const api=await run(...Object.values(env));
  await tick();
  const local=async()=>{ await api.openWallet(); await tick(); nodes.to.value=B; nodes.amount.value="1"; };
  return {api,n:nodes,s:state,win,provider,local};
}

test("Mirror",async()=>{
  assert.equal(html,read("../../sites/wallet/index.html"));
  // The old address gives the same page until sites/app/_redirects sends it to the new one.
  if(existsSync(old("index.html"))) assert.equal(html,read(old("index.html")));
  await setup();
});

test("Version",async()=>{
  for(const folder of ["../web/","../../sites/wallet/"]) assert.deepEqual(JSON.parse(read(folder+"version.json")),{script:version});
  if(existsSync(old("index.html"))) assert.deepEqual(JSON.parse(readFileSync(old("version.json"),"utf8")),{script:version});
  // An old page, then a version that cannot be read: neither asks for a signature.
  for(const [answer,why] of [['{"script":"sha256-'+"A".repeat(43)+'="}',/nother version/],["<!doctype html>",/could not check/]]){
    const {s,n,local}=await setup();
    await local();
    await n.btnSend.onclick();
    s.version=answer;
    await n.confirmSend.onclick();
    assert.match(n.sendInfo.textContent,why);
    assert.deepEqual([s.signs,s.broadcasts],[0,0]);
    s.version=undefined;
    await n.btnSend.onclick();
    await n.confirmSend.onclick();
    assert.deepEqual([s.signs,s.broadcasts],[1,1]);
  }
});

test("Address",async()=>{
  const {api}=await setup();
  assert.ok(api.validAddress(A) && api.validAddress(B));
  for(const bad of [A.slice(0,-6)+"nrql8a",B.slice(0,-1)+"s",A.toUpperCase(),A+"z","dendra1",B.replace("dendra","osmo")])
    assert.equal(api.validAddress(bad),false);
});

test("Units",async()=>{
  const {api}=await setup();
  assert.equal(api.toMicro("0,000001"),1n);
  assert.equal(api.toDisplay(api.toMicro("9007199254740993.000001")),"9007199254740993.000001");
  for(const x of ["1.0000001","0","-1","1e4","Infinity","9".repeat(72),"1,2.3"]) assert.throws(()=>api.toMicro(x));
});

test("Public",async()=>{
  const {s,n,win}=await setup();
  n.lookup.value=A;
  n.viewAddress.onclick();
  await tick();
  assert.match(n.accountMode.textContent,/Read only/);
  assert.equal(n.balDNDR.textContent,"2");
  assert.ok(n.sendCard.classes.has("hidden") && n.openCard.classes.has("hidden"));
  await n.openBtn.onclick();
  await n.btnSend.onclick();
  assert.equal(s.posts+s.signs,0);
  n.mask.onclick();
  assert.equal(n.balDNDR.textContent,"••••");
  await n.btnCopyAddr.onclick();
  assert.deepEqual(s.copies,[A]);
  win.emit("pagehide");
  assert.equal(n.address.textContent,"—");
  assert.equal(n.lookup.value,"");
});

test("Extension",async()=>{
  const {s,n,win,provider}=await setup();
  await n.connectKeplr.onclick();
  assert.match(n.accessStatus.textContent,/unavailable/);
  win.keplr=provider;
  win.other={experimentalSuggestChain:()=>assert.fail()};
  s.locked=true;
  await n.connectKeplr.onclick();
  assert.match(n.accessStatus.textContent,/did not connect/);
  s.known=true;
  s.locked=false;
  await n.connectKeplr.onclick();
  assert.deepEqual(s.requests,["add dendra","enable dendra","enable dendra"]);
  assert.match(n.accountMode.textContent,/Keplr/);
  n.to.value=B;
  n.amount.value="1";
  await n.btnSend.onclick();
  assert.match(n.confirmSend.textContent,/Keplr/);
  s.prompt=()=>win.emit("keplr_keystorechange");
  await n.confirmSend.onclick();
  assert.equal(s.broadcasts,0);
  assert.equal(n.amount.value+n.to.value+n.summary.textContent,"");
  assert.equal(n.balDNDR.textContent,"?");
});

test("Balance",async()=>{
  const {s,n,api,local}=await setup();
  await local();
  const wait=Promise.withResolvers();
  s.funds=wait.promise;
  const first=api.refreshBalance();
  await tick();
  s.funds=undefined;
  await api.refreshBalance();
  wait.resolve("999999");
  await first;
  assert.equal(n.balDNDR.textContent,"?");
  s.funds="0";
  await api.refreshBalance();
  assert.equal(n.balDNDR.textContent,"0");
});

test("Review",async()=>{
  const {s,n,local}=await setup();
  await local();
  n.memo.value="test";
  await n.btnMax.onclick();
  assert.equal(n.amount.value,"1.99975");
  assert.match(n.summary.textContent,/Balance after · 0 DNDR/);
  assert.equal(s.signs,0);
  n.amount.value="1";
  n.amount.emit("input");
  assert.equal(n.review.hidden,true);
  await n.btnSend.onclick();
  s.fee="300";
  await n.confirmSend.onclick();
  assert.equal(s.signs,0);
  assert.match(n.summary.textContent,/0.0003 DNDR/);
  await Promise.all([n.confirmSend.onclick(),n.confirmSend.onclick()]);
  assert.equal(s.broadcasts,1);
  assert.equal(s.last.msgs[0].value.amount[0].amount,"1000000");
  assert.equal(s.last.memo,"test");
  assert.match(n.sendInfo.textContent,/Confirmed/);
  await n.copyTx.onclick();
  assert.deepEqual(s.copies,[hash]);
  assert.equal(n.amount.value,"");
});

test("Payout between review and confirm",async()=>{
  // A miner paid between the review and the confirmation holds more than the review showed: nothing the
  // user approved changed, so the transfer goes out without a second review.
  const {s,n,local}=await setup();
  await local();
  await n.btnSend.onclick();
  assert.equal(n.review.hidden,false);
  s.funds="5000000";
  await n.confirmSend.onclick();
  assert.equal(s.broadcasts,1);
  assert.doesNotMatch(n.sendInfo.textContent,/Details changed/);
  assert.match(n.sendInfo.textContent,/Confirmed/);
});

test("Balance that fell between review and confirm",async()=>{
  const {s,n,local}=await setup();
  await local();
  await n.btnSend.onclick();
  assert.match(n.summary.textContent,/Balance after · 0\.99975 DNDR/);
  s.funds="1500000";
  await n.confirmSend.onclick();
  assert.equal(s.signs,0,"signed with a balance after that is not true any more");
  assert.match(n.sendInfo.textContent,/Details changed\. Check the new review/);
  assert.match(n.summary.textContent,/Balance after · 0\.49975 DNDR/);
  await n.confirmSend.onclick();
  assert.deepEqual([s.signs,s.broadcasts],[1,1]);
});

test("Review that could not be drawn whole",async()=>{
  const {s,n,local}=await setup();
  await local();
  const drawn=n.summary.replaceChildren;
  n.summary.replaceChildren=function(...x){ drawn.apply(this,x); if(x.length) throw new Error("a row is missing"); };
  await n.btnSend.onclick();
  assert.equal(n.review.hidden,true,"half a review stays open");
  assert.match(n.sendInfo.textContent,/^Nothing broadcast/);
  n.summary.replaceChildren=drawn;
  await n.confirmSend.onclick();
  assert.equal(s.signs,0,"half a review was confirmed");
});

test("Refusals",async()=>{
  const {s,n,local}=await setup();
  await local();
  for(const [to,amount] of [[A,"1"],[B,"2"],[B,"0.0000001"],[B+"x","1"]]){
    n.to.value=to;
    n.amount.value=amount;
    await n.btnSend.onclick();
    assert.equal(n.review.hidden,true);
  }
  n.to.value=B;
  await n.btnSend.onclick();
  s.chain="other";
  await n.confirmSend.onclick();
  assert.equal(s.signs,0);
  assert.match(n.sendInfo.textContent,/chain-id/);
});

test("Signature",async()=>{
  const {s,n,local}=await setup();
  await local();
  s.reject=true;
  await n.btnSend.onclick();
  await n.confirmSend.onclick();
  assert.match(n.sendInfo.textContent,/declined/);
  assert.equal(n.amount.value,"1");
  s.reject=false;
  s.changeFee=true;
  await n.btnSend.onclick();
  await n.confirmSend.onclick();
  assert.equal(s.broadcasts,0);
  assert.match(n.sendInfo.textContent,/signed details changed/);
});

test("Reconcile",async()=>{
  const {s,n,local}=await setup();
  await local();
  s.error=new Error("lost response");
  await n.btnSend.onclick();
  await n.confirmSend.onclick();
  assert.match(n.sendInfo.textContent,/unknown/);
  assert.equal(n.btnSend.disabled,true);
  n.btnLock.onclick();
  await local();
  assert.equal(n.btnSend.disabled,true);
  s.inclusion={height:72,hash};
  await n.checkTx.onclick();
  assert.equal(n.btnSend.disabled,true);
  s.inclusion={height:72,hash,code:5};
  await n.checkTx.onclick();
  assert.match(n.sendInfo.textContent,/Failed on chain/);
  assert.equal(n.btnSend.disabled,false);
  assert.equal(s.broadcasts,1);
});

test("QR",async()=>{
  const {api}=await setup();
  // Decode the data path and check all 15 parity syndromes independently.
  for(const addr of [A,B]){
    const qr=api.addressQR(addr);
    assert.equal(qr.length,29);
    const bits=[];
    const pairs=[28,26,24,22,20,18,16,14,12,10,8,5,3,1];
    pairs.forEach((right,i)=>{
      for(let j=0;j<29;j++){
        const y=i%2 ? j : 28-j;
        for(const x of [right,right-1]){
          if(x===6 || y===6 || (x<9 && (y<9 || y>20)) || (x>20 && y<9) ||
             (x>=20 && x<=24 && y>=20 && y<=24)) continue;
          bits.push(Number(qr[y][x]) ^ (1-((x+y)&1)));
        }
      }
    });
    const readBits=(start,n)=>parseInt(bits.slice(start,start+n).join(""),2);
    assert.equal(bits.length,567);
    assert.equal(readBits(0,4),4);
    assert.equal(readBits(4,8),45);
    assert.equal(Array.from({length:45},(_,i)=>String.fromCharCode(readBits(12+i*8,8))).join(""),addr);
    for(let root=0;root<15;root++){
      let v=0;
      for(let i=0;i<70;i++){
        for(let shift=0;shift<root;shift++) v=v>127 ? (v*2)^285 : v*2;
        v^=readBits(i*8,8);
      }
      assert.equal(v,0);
    }
    assert.equal(readBits(560,7),0);
  }
});

function transfer(i,from,to){
  return {txhash:i.toString(16).padStart(64,"0"),height:String(i),timestamp:"2026-01-02T03:04:05Z",
    code:0,events:[{type:"transfer",attributes:[{key:"sender",value:from},{key:"recipient",value:to},
      {key:"amount",value:"100udndr"}]}]};
}

test("History",async()=>{
  const {api}=await setup();
  const self=transfer(61,A,A);
  const sent=[self,...Array.from({length:22},(_,i)=>transfer(60-i*2,A,B))];
  const received=[self,...Array.from({length:21},(_,i)=>transfer(59-i*2,B,A))];
  const read=api.activityReader(A,"all",async p=>{
    const list=p.get("query").includes("sender") ? sent : received;
    assert.equal(p.get("order_by"),"ORDER_BY_DESC");
    const start=(Number(p.get("page"))-1)*20;
    return {tx_responses:list.slice(start,start+20),total:String(list.length)};
  });
  const a=await read(), b=await read(), c=await read();
  assert.deepEqual([a.rows.length,b.rows.length,c.rows.length,c.more],[20,20,4,false]);
  const all=[...a.rows,...b.rows,...c.rows];
  assert.equal(all.filter(r=>r.direction==="Self").length,1);
  assert.deepEqual(all.map(r=>Number(r.height)),Array.from({length:44},(_,i)=>61-i));
  const two=transfer(1,A,B);
  two.events.push(two.events[0]);
  assert.equal(new Set(api.transferRows(two,A).map(r=>r.id)).size,2);
  assert.equal(api.transferRows({...two,code:5},A).length,0);
  assert.throws(()=>api.transferRows({...two,code:undefined},A));
});

test("Coverage",async()=>{
  const {api}=await setup();
  const query=async p=>{
    if(p.get("query").includes("sender")) throw new Error();
    return {tx_responses:[transfer(2,B,A)],total:"1"};
  };
  const partial=await api.activityReader(A,"all",query)();
  assert.equal(partial.partial,true);
  assert.equal(partial.rows[0].direction,"Received");
  assert.equal((await api.activityReader(A,"sender",query)()).successful,false);
  assert.equal((await api.activityReader(A,"recipient",query)()).partial,false);
  assert.equal((await api.activityReader(A,"all",async()=>({}))()).successful,false);
});

test("One search at a time",async()=>{
  const {api}=await setup();
  let running=0, busy=1;
  const query=async p=>{
    assert.equal(++running,1);
    await tick();
    running--;
    if(p.get("query").includes("recipient") && busy-->0) throw Object.assign(new Error(),{status:503});
    return {tx_responses:[p.get("query").includes("sender") ? transfer(3,A,B) : transfer(2,B,A)],total:"1"};
  };
  const whole=await api.activityReader(A,"all",query)();
  assert.deepEqual([whole.rows.length,whole.partial],[2,false]);
  busy=2;
  assert.equal((await api.activityReader(A,"all",query)()).partial,true);
});

test("Refused history",async()=>{
  const x=await setup();
  await x.local();
  const shown=async status=>{ x.s.searchStatus=status; await x.n.reloadActivity.onclick(); return x.n.activityStatus.textContent; };
  assert.match(await shown(403),/more transactions than this query endpoint lists/);
  assert.match(await shown(503),/try again/);
  assert.match(await shown(0),/No confirmed DNDR transfers/);
});

test("Bundle",async t=>{
  const { SigningStargateClient,GasPrice }=await loadBundle(t);
  const client=await SigningStargateClient.offline({},{gasPrice:GasPrice.fromString("0.0025udndr")});
  client.simulate=async()=>100000;
  const fee=await client.calculateFeeForTransaction(A,[],"","auto");
  assert.equal(fee.amount[0].denom,"udndr");
  assert.ok(Number(fee.amount[0].amount)>0);
  client.sign=async()=>({bodyBytes:Uint8Array.of(1),authInfoBytes:Uint8Array.of(2),signatures:[]});
  client.broadcastTx=async bytes=>Array.from(bytes);
  assert.deepEqual(await client.signAndBroadcast(A,[],fee),[10,1,1,18,1,2]);
});

test("Disconnect",async()=>{
  const {s,n,win,provider}=await setup();
  const wait=Promise.withResolvers();
  win.keplr=provider;
  provider.enable=()=>wait.promise;
  const first=n.connectKeplr.onclick();
  await tick();
  n.lookup.value=B;
  n.viewAddress.onclick();
  wait.resolve();
  await first;
  assert.equal(n.address.textContent,B);
  assert.match(n.accountMode.textContent,/Read only/);
  assert.equal(s.signs,0);
  n.btnLock.onclick();
  const accounts=Promise.withResolvers();
  provider.getOfflineSigner=()=>({getAccounts:()=>accounts.promise,signDirect:()=>assert.fail()});
  const second=n.connectKeplr.onclick();
  await tick();
  n.lookup.value=B;
  n.viewAddress.onclick();
  accounts.resolve([{address:A}]);
  await second;
  assert.equal(n.address.textContent,B);
  assert.match(n.accountMode.textContent,/Read only/);
});

test("Changes",async()=>{
  const {s,n,local}=await setup();
  await local();
  n.memo.value="\u202e";
  await n.btnSend.onclick();
  assert.equal(n.review.hidden,true);
  n.memo.value="public";
  await n.btnSend.onclick();
  n.memo.value="other";
  await n.confirmSend.onclick();
  assert.equal(s.signs,0);
  n.rpc.emit("input");
  assert.equal(n.review.hidden,true);
  assert.equal(n.balDNDR.textContent,"?");
});

test("NodeRejection",async()=>{
  const {s,n,local}=await setup();
  await local();
  s.error={code:12,codespace:"sdk",log:"invalid"};
  await n.btnSend.onclick();
  await n.confirmSend.onclick();
  assert.match(n.sendInfo.textContent,/Rejected by the node/);
  assert.equal(n.btnSend.disabled,false);
  assert.equal(n.amount.value,"1");
});

test("Identity",async()=>{
  const {s,n,local}=await setup();
  await local();
  await n.btnSend.onclick();
  s.account=B;
  await n.confirmSend.onclick();
  assert.equal(s.signs,0);
  assert.match(n.sendInfo.textContent,/Account changed/);
});

test("Headers",()=>{
  // A browser takes the digest of a script with LF line endings, whatever the file holds.
  const digest="'sha256-"+createHash("sha256").update(moduleText.replaceAll("\r\n","\n")).digest("base64")+"'";
  const policy=read("../../sites/wallet/_headers").split("\n").filter(line=>line.startsWith("  Content-Security-Policy:"));
  assert.equal(policy.length,1);
  assert.ok(policy[0].includes("script-src 'self' "+digest+";"));
  if(!existsSync(old("index.html"))) return;
  const headers=read("../../sites/app/_headers");
  for(const path of ["/wallet/","/wallet/*"]){
    const lines=headers.split("\n"+path+"\n")[1].split("\n\n")[0].split("\n");
    // The policy of the site does not name this script: the rule must drop it, or the page would not run.
    assert.ok(lines.includes("  ! Content-Security-Policy"),path);
    const rule=lines.find(line=>line.startsWith("  Content-Security-Policy:"));
    assert.ok(rule.includes("script-src 'self' "+digest+";"));
  }
});

function bookmarks(){
  const data=new Map(), writes=[];
  return {data,writes,getItem:key=>data.get(key),
    setItem(key,value){ writes.push(key); data.set(key,value); },
    removeItem:key=>data.delete(key)};

}
function watch(n,addr){
  n.chooseWatch.onclick();
  n.lookup.value=addr;
  n.viewAddress.onclick();
}
function edit(n,index,value,remember=false){
  n.walletList.children[index].children[1].onclick();
  n.walletAlias.value=value;
  n.remember.checked=remember;
  n.saveName.onclick();
}
function choose(n,index){ return n.walletList.children[index].children[0].onclick(); }

test("Home",async()=>{
  for(const id of moduleText.matchAll(/\$\("([^"]+)"\)/g)) assert.ok(html.includes('id="'+id[1]+'"'),id[1]);
  assert.doesNotMatch(html,/Osmosis|navTrade|miner-presence|sampleBars|DemoAccounts|id="miners"/i);
  const {n}=await setup();
  n.btnImportToggle.onclick();
  assert.equal(n.setupPanel.hidden,false);
  assert.equal(n.btnCreate.hidden,true);
  assert.equal(n.importBox.classes.has("hidden"),false);
  n.mnemonicIn.value="discard this placeholder";
  n.cancelSetup.onclick();
  assert.equal(n.mnemonicIn.value,"");
  assert.equal(n.landing.hidden,false);
  assert.equal(n.setupPanel.hidden,true);
});

test("CreateCancel",async()=>{
  const {n,s,win}=await setup();
  const wait=Promise.withResolvers();
  s.generation=wait.promise;
  n.chooseCreate.onclick();
  const first=n.btnCreate.onclick();
  n.cancelSetup.onclick();
  wait.resolve({mnemonic:"discarded fixture"});
  await first;
  assert.equal(n.mnemonicOut.textContent,"");
  n.chooseCreate.onclick();
  s.generation={mnemonic:"display fixture"};
  await n.btnCreate.onclick();
  assert.equal(n.mnemonicOut.textContent,"display fixture");
  assert.equal(n.btnCreate.hidden,true);
  win.emit("pagehide");
  assert.equal(n.mnemonicOut.textContent,"");
  assert.equal(win.__pendingMnemonic,null);
});

test("SwitchLocal",async()=>{
  const {n,s,local}=await setup();
  await local();
  n.send.onclick();
  await n.btnSend.onclick();
  assert.equal(n.review.hidden,false);
  n.selectAccount.onclick();
  n.addWallet.onclick();
  assert.equal(n.lockFromHome.hidden,false);
  watch(n,B);
  await tick();
  assert.equal(n.address.textContent,B);
  assert.equal(n.send.hidden,true);
  assert.equal(n.summary.textContent+n.amount.value+n.memo.value+n.to.value,"");
  n.selectAccount.onclick();
  assert.equal(n.walletList.children.length,2);
  edit(n,0,"Daily");
  assert.equal(n.walletName.textContent,"Watch 1");
  await choose(n,0);
  assert.equal(n.walletName.textContent,"Daily");
  assert.equal(n.address.textContent,A);
  assert.match(n.accountMode.textContent,/Local/);
  assert.equal(n.send.hidden,false);
  await n.confirmSend.onclick();
  assert.equal(s.signs+s.broadcasts,0);
  n.btnLock.onclick();
  assert.equal(n.resume.hidden,true);
  assert.equal(n.walletName.textContent,"");
  assert.equal(n.walletList.children.length,0);
  assert.equal(n.portfolio.hidden,true);
});

test("NameRules",async()=>{
  const {n}=await setup();
  watch(n,A);
  n.selectAccount.onclick();
  n.addWallet.onclick();
  watch(n,B);
  n.selectAccount.onclick();
  edit(n,0,"  Savings    A  ");
  assert.equal(n.walletList.children[0].children[0].text,"Savings A");
  for(const name of ["savings a","Ｓavings A"," \u200b ","\u202eabc","a".repeat(25),"   "]){
    edit(n,1,name);
    assert.ok(n.nameError.textContent,name);
    assert.equal(n.walletName.textContent,"Watch 2");
    n.cancelName.onclick();
  }
  edit(n,1,"W".repeat(24));
  assert.equal(n.walletName.textContent,"W".repeat(24));
});

test("SavedPublic",async()=>{
  const storage=bookmarks();
  const {n,local}=await setup(storage);
  await local();
  n.selectAccount.onclick();
  edit(n,0,"Private");
  assert.equal(storage.data.size,0);
  assert.deepEqual(storage.writes,[]);
  edit(n,0,"Daily",true);
  assert.deepEqual(JSON.parse([...storage.data.values()][0]),[{addr:A,name:"Daily"}]);
  n.btnLock.onclick();
  n.resume.onclick();
  await choose(n,0);
  assert.match(n.accountMode.textContent,/Read only/);
  assert.equal(n.send.hidden,true);
  const fresh=await setup(storage);
  assert.equal(fresh.n.resume.hidden,false);
  fresh.n.resume.onclick();
  assert.equal(fresh.n.walletList.children.length,1);
  await choose(fresh.n,0);
  assert.equal(fresh.n.walletName.textContent,"Daily");
  await fresh.n.btnSend.onclick();
  assert.equal(fresh.s.signs+fresh.s.broadcasts,0);
  fresh.n.selectAccount.onclick();
  edit(fresh.n,0,"Daily",false);
  assert.equal(storage.data.size,0);
});

test("StorageFailure",async()=>{
  const storage=bookmarks();
  storage.getItem=()=>JSON.stringify([null,{addr:"invalid",name:"bad"},
    {addr:A,name:"Watch",signer:true},{addr:B,name:"watch"}]);
  storage.setItem=()=>{ throw new Error("quota"); };
  const {n}=await setup(storage);
  n.resume.onclick();
  assert.equal(n.walletList.children.length,1);
  await choose(n,0);
  assert.equal(n.send.hidden,true);
  n.selectAccount.onclick();
  edit(n,0,"New name",true);
  assert.match(n.nameError.textContent,/unavailable/);
  assert.equal(n.walletName.textContent,"Watch");
});

test("SwitchKeplr",async()=>{
  const {n,s,win,provider}=await setup();
  win.keplr=provider;
  await n.connectKeplr.onclick();
  n.selectAccount.onclick();
  n.addWallet.onclick();
  watch(n,B);
  n.selectAccount.onclick();
  await choose(n,0);
  assert.match(n.accountMode.textContent,/Keplr/);
  assert.equal(n.send.hidden,false);
  n.selectAccount.onclick();
  n.addWallet.onclick();
  watch(n,B);
  s.account=B;
  n.selectAccount.onclick();
  await choose(n,0);
  assert.equal(n.portfolio.hidden,true);
  assert.match(n.accessStatus.textContent,/reconnect/);
  assert.equal(s.signs,0);
});

test("KeplrSession",async()=>{
  const {n,s,win,provider}=await setup();
  win.keplr=provider;
  await n.connectKeplr.onclick();
  n.selectAccount.onclick();
  n.addWallet.onclick();
  watch(n,B);
  win.emit("keplr_keystorechange");
  n.selectAccount.onclick();
  await choose(n,0);
  assert.match(n.accountMode.textContent,/Read only/);
  assert.equal(n.send.hidden,true);
  assert.equal(s.broadcasts,0);
});

test("PromptIdentity",async()=>{
  for(const change of ["provider","account","lock"]){
    const {n,s,win,provider}=await setup();
    win.keplr=provider;
    await n.connectKeplr.onclick();
    await tick();
    n.to.value=B;
    n.amount.value="1";
    await n.btnSend.onclick();
    s.prompt=()=>{
      if(change==="provider") win.keplr={...provider};
      if(change==="account") s.account=B;
      if(change==="lock") n.btnLock.onclick();
    };
    await n.confirmSend.onclick();
    assert.equal(s.signs,1);
    assert.equal(s.broadcasts,0,change);
  }
});

test("Panels",async()=>{
  const {n,local}=await setup();
  await local();
  n.send.onclick();
  await n.btnSend.onclick();
  assert.equal(n.sendCard.hidden,false);
  assert.equal(n.review.hidden,false);
  n.receive.onclick();
  assert.equal(n.receivePanel.hidden,false);
  assert.equal(n.sendCard.hidden,true);
  assert.equal(n.review.hidden,true);
  n.selectAccount.onclick();
  n.addWallet.onclick();
  watch(n,B);
  assert.equal(n.receivePanel.hidden,true);
  n.send.onclick();
  assert.equal(n.sendCard.hidden,true);
});

test("SwitchInFlight",async()=>{
  const {n,s,local}=await setup();
  await local();
  const wait=Promise.withResolvers();
  await n.btnSend.onclick();
  s.prompt=()=>wait.promise;
  const sending=n.confirmSend.onclick();
  await tick();
  assert.equal(s.signs,1);
  n.selectAccount.onclick();
  n.addWallet.onclick();
  watch(n,B);
  wait.resolve();
  await sending;
  assert.equal(s.broadcasts,0);
  assert.equal(n.address.textContent,B);
  assert.equal(n.sendInfo.textContent,"");
  assert.equal(n.send.hidden,true);
});

test("QuickRename",async()=>{
  const {n,win,provider}=await setup();
  win.keplr=provider;
  await n.connectKeplr.onclick();
  n.renameCurrent.onclick();
  assert.equal(n.walletAlias.value,"Keplr 1");
  n.walletAlias.value="Personal";
  n.saveName.onclick();
  assert.equal(n.walletName.textContent,"Personal");
  n.addWallet.onclick();
  assert.equal(n.lockFromHome.hidden,false);
  n.lockFromHome.onclick();
  assert.equal(n.resume.hidden,true);
});

test("MaskZero",async()=>{
  const {n,s,local}=await setup();
  s.funds="0";
  await local();
  assert.match(n.balanceState.textContent,/No funds/);
  n.mask.onclick();
  assert.equal(n.balanceState.hidden,true);
  n.mask.onclick();
  assert.equal(n.balanceState.hidden,false);
});
test("Saved contacts",async()=>{
  const storage=bookmarks();
  const {n,local}=await setup(storage);
  await local();
  const save=(dest,label)=>{n.to.value=dest;n.contactAlias.value=label;n.saveContact.onclick()};
  save("invalid","Vendor");
  const key="dendra.wallet.contacts.v2";
  assert.equal(storage.getItem(key),undefined);
  save(B,"Vendor");
  assert.deepEqual(JSON.parse(storage.getItem(key)),[[B,"Vendor"]]);
  save(A,"vendor");
  assert.deepEqual(JSON.parse(storage.getItem(key)),[[B,"Vendor"]]);
  const fresh=await setup(storage);
  assert.equal(fresh.n.contactBook.children.length,1);
  fresh.n.contactBook.children[0].children.at(-1).onclick();
  assert.equal(storage.getItem(key),undefined);
});
test("Reopen inclusion",async()=>{
  const tab=bookmarks(),key="dendra.wallet.inclusion.v2";
  const {s,n,local}=await setup(undefined,tab);
  await local();
  s.error=new Error("lost response");
  await n.btnSend.onclick();
  await n.confirmSend.onclick();
  const rows=JSON.parse(tab.getItem(key));
  assert.deepEqual(rows,[{from:A,chain:"dendra",hash,kind:"send",sequence:1}]);
  const fresh=await setup(undefined,tab);
  await fresh.local();
  assert.equal(fresh.n.btnSend.disabled,true);
  assert.equal(fresh.n.checkTx.hidden,false);
  assert.equal(fresh.s.broadcasts,0);
  fresh.s.inclusion={height:72,hash,code:0};
  await fresh.n.checkTx.onclick();
  assert.equal(tab.getItem(key),undefined);
  assert.equal(fresh.s.broadcasts,0);
});
test("Reject unrelated inclusion",async()=>{
  const tab=bookmarks();
  tab.setItem("dendra.wallet.inclusion.v2",JSON.stringify([{from:A,chain:"other",hash},{from:A,chain:"dendra",hash:"invalid"}]));
  const {n,local}=await setup(undefined,tab);
  await local();
  assert.equal(n.btnSend.disabled,false);
});

// ---- what is signed: the page, with the library it loads and an extension that signs nothing real
const vectors=JSON.parse(read("signing-vectors.json"));
const bundlePath="../web"+moduleText.match(/import\("\.(\/vendor\/[^"]+\.js)"\)/)[1];
const loadBundle=t=>{
  if(!("self" in globalThis)){
    globalThis.self=globalThis;
    t.after(()=>{ delete globalThis.self; });
  }
  return import(bundlePath);
};
const hex=bytes=>Buffer.from(bytes).toString("hex");
const wire=(field,content)=>{     // a field of bytes, as protobuf writes it
  const size=[];
  let n=content.length;
  do{ size.push(n>127 ? n%128+128 : n); n=Math.floor(n/128); }while(n);
  return Buffer.concat([Buffer.from([field*8+2,...size]),content]);
};
const varint=value=>{
  const out=[];
  let n=BigInt(value);
  for(;n>127n;n>>=7n) out.push(Number(n&127n)|128);
  return Buffer.from([...out,Number(n)]);
};
const sorted=v=>Array.isArray(v) ? v.map(sorted) : v && typeof v==="object" ?
  Object.fromEntries(Object.keys(v).sort().map(k=>[k,sorted(v[k])])) : v;
const aminoText=doc=>JSON.stringify(sorted(doc)).replaceAll("&","\\u0026").replaceAll("<","\\u003c").replaceAll(">","\\u003e");
const signature=Buffer.alloc(64,7);
const DAY=86400, CLOCK=Date.UTC(2028,2,1)/1000;     // later than every end of the vectors
// The page connected to an extension whose key signs in amino only, or directly. change: what it does to the document.
async function connected(t,{amino=true,v=vectors.vectors[0],key={},source:own,tab}={}){
  const bundle=await loadBundle(t), page=await setup(undefined,tab,bundle), {s,n,win,provider,api}=page;
  t.mock.timers.reset();
  t.mock.timers.enable({apis:["Date"],now:CLOCK*1000});     // the clock of the device: the ends are not worked out from it
  Object.assign(s,{account:vectors.signer,funds:String(2n**65n),sequence:Number(v.sequence),accountNumber:Number(v.account_number),
    fee:v.fee,gas:v.gas,asked:[],sent:[],known:true});
  const answer=(how,addr,doc)=>{
    s.signs++;
    s.asked.push({how,addr,doc:how==="amino" ? JSON.parse(JSON.stringify(doc)) : {...doc}});
    return {signed:s.change ? s.change(doc) ?? doc : doc,signature:{pub_key:{type:"tendermint/PubKeySecp256k1",value:""},signature:signature.toString("base64")}};
  };
  const source=own ?? {
    getAccounts:async()=>[{address:s.account,algo:"secp256k1",pubkey:Uint8Array.from(Buffer.from(vectors.public_key,"hex"))}],
    signDirect:async(addr,doc)=>{ if(amino) throw new Error("this key does not sign directly"); await s.prompt?.(); return answer("direct",addr,doc); },
    signAmino:async(addr,doc)=>{ await s.prompt?.(); return answer("amino",addr,doc); }
  };
  provider.getOfflineSigner=()=>source;
  if(key) provider.getKey=async()=>({bech32Address:s.account,isNanoLedger:amino,...key});
  win.keplr=provider;
  // What the card of the miners gives to send(): written here again, so this bench needs none.
  const said={}, shown={}, typed={};
  for(const kind of ["add","withdraw","grant","revoke","addFor","withdrawFor"]) api.forms[kind]={draft:()=>({...typed}),say:text=>{ said[kind]=text; },draw:review=>{ shown[kind]=review; },
    focus(){},facts:async()=>({...s.facts})};
  const write=(v,amount=v.amount ? api.toDisplay(v.amount) : "")=>{
    for(const name of Object.keys(typed)) delete typed[name];
    if(v.kind==="send"){ n.to.value=v.to; n.amount.value=amount; n.memo.value=v.memo; }
    else Object.assign(typed,{to:v.to ?? "",amount,memo:v.memo});
    if(v.kind==="grant"){ s.time=Number(v.end)-30*86400; Object.assign(typed,{types:v.types,days:30}); }
    if(v.kind==="revoke") typed.grants=v.grants;
    if(v.owner) typed.owner=v.owner;
  };
  await n.connectKeplr.onclick();
  await tick();
  const told=kind=>kind==="send" ? n.sendInfo.textContent : said[kind];
  const pay=async v=>{ write(v); await api.send("review",v.kind); await api.send("confirm",v.kind); };
  return {...page,bundle,write,told,pay,shown,typed};
}

test("Signed bytes",async t=>{
  assert.ok(vectors.vectors.length>=10);
  for(const amino of [false,true]) for(const v of vectors.vectors){
    const name=v.name+(amino ? ", amino" : ", direct");
    const {s,n,pay,told}=await connected(t,{amino,v});
    await pay(v);
    assert.equal(s.asked.length,1,name+": "+told(v.kind));
    const [{how,addr,doc}]=s.asked;
    assert.equal(how,amino ? "amino" : "direct",name);
    assert.equal(addr,vectors.signer,name);
    if(amino) assert.equal(aminoText(doc),v.sign_amino,name);
    else assert.equal(hex(Buffer.concat([wire(1,Buffer.from(doc.bodyBytes)),wire(2,Buffer.from(doc.authInfoBytes)),wire(3,Buffer.from(doc.chainId)),
      Buffer.from([32]),varint(doc.accountNumber)])),v.sign_direct,name);
    const body=Buffer.from(v.body,"hex"), auth=Buffer.from(amino ? v.auth_amino : v.auth_direct,"hex");
    assert.deepEqual(s.sent.map(hex),[hex(Buffer.concat([wire(1,body),wire(2,auth),wire(3,signature)]))],name);
    assert.match(n.sendInfo.textContent,{grant:/^Authorization given, in block 70\. /,revoke:/^Authorizations taken back, in block 70\. /}[v.kind] ?? /^Confirmed in block 70\. /,name);
  }
});

test("Message bytes",async t=>{
  const {registry,aminoTypes}=await loadBundle(t);
  const {api}=await setup();
  for(const v of vectors.vectors){
    const more=v.types?.map(type=>({type,end:Number(v.end)})) ?? v.grants ?? [{owner:v.owner}];
    const msgs=more.map(one=>api.message(v.kind,vectors.signer,one.grantee ?? v.to,v.amount && BigInt(v.amount),one));
    assert.deepEqual(msgs.map(msg=>hex(registry.encode(msg))),v.messages,v.name);
    assert.deepEqual(msgs.map(msg=>aminoTypes.toAmino(msg)),JSON.parse(v.sign_amino).msgs,v.name);
    assert.deepEqual(msgs.map(msg=>hex(registry.encode(aminoTypes.fromAmino(aminoTypes.toAmino(msg))))),v.messages,v.name);
    assert.deepEqual(msgs.map(msg=>hex(registry.encode(registry.lookupType(msg.typeUrl).decode ?
      {typeUrl:msg.typeUrl,value:registry.decode({typeUrl:msg.typeUrl,value:registry.encode(msg)})} : msg))),v.messages,v.name+", read back");
  }
  assert.throws(()=>api.message("other",A,B,1n),/does not sign that/);
});

test("Amounts and types that are refused",async t=>{
  const {registry,aminoTypes}=await loadBundle(t);
  const stake=["/dendra.jobs.v1.MsgAddStake","/dendra.jobs.v1.MsgUnbondStake"], good={creator:B,minerId:"dm1x",amount:"1"};
  const ways=[(typeUrl,value)=>registry.encode({typeUrl,value}),(typeUrl,value)=>registry.lookupType(typeUrl).encode(value).finish(),
    (typeUrl,value)=>aminoTypes.toAmino({typeUrl,value}),
    (typeUrl,{creator,minerId,amount})=>aminoTypes.fromAmino({type:typeUrl,value:{creator,miner_id:minerId,amount}})];
  for(const typeUrl of stake) for(const way of ways){
    for(const amount of [1n,"1",(1n<<64n)-1n,"18446744073709551615"]) way(typeUrl,{...good,amount});
    for(const amount of [0n,"0","00","01",-1n,"-1","1.5","1e3","0x10",""," 1","1\n","+1",1n<<64n,"18446744073709551616",1n<<70n,5,1.5,-1,0,NaN,null,undefined,true,["1"],{}])
      assert.throws(()=>way(typeUrl,{...good,amount}),/whole number/,typeUrl+" takes "+typeof amount+" "+String(amount));
    for(const missing of ["creator","minerId"]) for(const value of ["",undefined,null,7])
      assert.throws(()=>way(typeUrl,{...good,[missing]:value}),/needs/,missing+" "+value);
  }
  const all=["/cosmos.authz.v1beta1.MsgExec","/cosmos.authz.v1beta1.MsgGrant","/cosmos.authz.v1beta1.MsgRevoke","/cosmos.bank.v1beta1.MsgSend",...stake].sort();
  assert.deepEqual([...registry.types.keys()].sort(),all);
  assert.deepEqual(Object.keys(aminoTypes.register).sort(),all);
  for(const typeUrl of ["/cosmos.bank.v1beta1.MsgMultiSend","/cosmos.authz.v1beta1.MsgExecCompat","/cosmos.feegrant.v1beta1.MsgGrantAllowance","/cosmos.staking.v1beta1.MsgDelegate","/dendra.jobs.v1.MsgUpdateMiner"]){
    assert.throws(()=>registry.encode({typeUrl,value:{}}),/Unregistered/);
    assert.throws(()=>aminoTypes.toAmino({typeUrl,value:{}}),/does not exist/);
  }
});

test("Amino only when the key cannot sign directly",async t=>{
  const [v]=vectors.vectors, bytes=Uint8Array.from(Buffer.from(vectors.public_key,"hex"));
  const getAccounts=async()=>[{address:vectors.signer,algo:"secp256k1",pubkey:bytes}];
  for(const [name,options,how] of [
    ["the extension says that it can",{amino:false},"direct"],
    ["the extension says that it cannot",{amino:true},"amino"],
    ["an extension that says nothing, with both ways",{amino:false,key:null},"direct"],
    ["an answer without the word",{amino:false,key:{isNanoLedger:undefined}},"direct"]]){
    const {s,n,pay}=await connected(t,options);
    await pay(v);
    assert.deepEqual(s.asked.map(a=>a.how),[how],name+": "+n.sendInfo.textContent);
    assert.equal(s.sent.length,1,name);
  }
  let asked=0;
  const only={getAccounts,async signAmino(_,doc){ asked++; return {signed:doc,signature:{signature:signature.toString("base64")}}; }};
  const {s,pay}=await connected(t,{source:only,key:null});
  await pay(v);
  assert.deepEqual([asked,s.sent.length],[1,1],"an extension without direct signing");
  for(const [name,options] of [
    ["no way to sign",{source:{getAccounts}}],
    ["amino only, and no such way",{source:{getAccounts,signDirect:()=>assert.fail()}}],
    ["the key of another account",{key:{bech32Address:A}}],
    ["a key that does not say its account",{key:{bech32Address:undefined}}]]){
    const {n}=await connected(t,options);
    assert.match(n.accessStatus.textContent,/did not connect/,name);
    assert.equal(n.portfolio.hidden,true,name);
  }
});

const clone=doc=>JSON.parse(JSON.stringify(doc));
const first=doc=>doc.msgs[0].value;
const tampered={
  chain:d=>{ d.chain_id="other"; },
  "account number":d=>{ d.account_number="99"; },
  sequence:d=>{ d.sequence="99"; },
  fee:d=>{ d.fee.amount[0].amount="501"; },
  "unit of the fee":d=>{ d.fee.amount[0].denom="other"; },
  "one more fee":d=>{ d.fee.amount.push({denom:"other",amount:"1"}); },
  "no fee":d=>{ d.fee.amount=[]; },
  gas:d=>{ d.fee.gas="200001"; },
  "payer of the fee":d=>{ d.fee.payer=A; },
  memo:d=>{ d.memo+=" "; },
  "no memo":d=>{ delete d.memo; },
  amount:d=>{ const m=first(d); if(Array.isArray(m.amount)) m.amount[0].amount="1"; else m.amount="1"; },
  "amount as a number":d=>{ const m=first(d); if(Array.isArray(m.amount)) m.amount[0].amount=Number(m.amount[0].amount); else m.amount=Number(m.amount); },
  "miner or recipient":d=>{ const m=first(d); m["miner_id" in m ? "miner_id" : "to_address"]="dm1other"; },
  creator:d=>{ const m=first(d); m["creator" in m ? "creator" : "from_address"]=A; },
  type:d=>{ d.msgs[0].type=d.msgs[0].type.endsWith("AddStake") ? "/dendra.jobs.v1.MsgUnbondStake" : "/dendra.jobs.v1.MsgAddStake"; },
  "one more message":d=>{ d.msgs.push(clone(d.msgs[0])); },
  "no message":d=>{ d.msgs=[]; },
  "messages in another shape":d=>{ d.msgs={0:d.msgs[0]}; },
  "one more field":d=>{ d.timeout_height="5"; },
  "one more field, empty":d=>{ d.other=undefined; },
  "one field for another":d=>{ delete d.memo; d.other="bench"; },
  "one more field in the message":d=>{ first(d).other="1"; },
  "one more field beside the message":d=>{ d.msgs[0].other="1"; }
};
test("Amino document that comes back changed",async t=>{
  for(const v of vectors.vectors.slice(0,3)){
    for(const [name,change] of Object.entries(tampered)) for(const where of ["in place","on a copy"]){
      const {s,pay,told}=await connected(t,{v});
      s.change=doc=>{ const own=where==="in place" ? doc : clone(doc); change(own); return own; };
      await pay(v);
      const label=[v.name,name,where].join(", ");
      assert.equal(s.signs,1,label+": "+told(v.kind));
      assert.equal(s.sent.length,0,label+" was sent");
      assert.match(told(v.kind),/^Nothing broadcast\. The signed details changed/,label);
    }
    for(const nothing of [null,"",[],7]){
      const {s,pay,told}=await connected(t,{v});
      s.change=()=>({valueOf:null,toJSON:null,...Object(nothing)});
      await pay(v);
      assert.equal(s.sent.length,0);
      assert.match(told(v.kind),/^Nothing broadcast/);
    }
    // The order of the fields says nothing. A document that reads well once and otherwise after is not the one that leaves.
    const {s,pay}=await connected(t,{v});
    s.change=doc=>{
      let reads=0;
      return Object.defineProperty(Object.fromEntries(Object.entries(clone(doc)).reverse()),"memo",{enumerable:true,get:()=>reads++ ? "later" : v.memo});
    };
    await pay(v);
    assert.deepEqual(s.sent.map(hex),[hex(Buffer.concat([wire(1,Buffer.from(v.body,"hex")),wire(2,Buffer.from(v.auth_amino,"hex")),wire(3,signature)]))]);
  }
});

test("Direct document that comes back changed",async t=>{
  const [,,other]=vectors.vectors, bytes=text=>Uint8Array.from(Buffer.from(text,"hex")), more=(own,...last)=>Uint8Array.from([...own,...last]);
  const ways={
    chain:d=>{ d.chainId="other"; },
    "account number":d=>{ d.accountNumber=99n; },
    "the body of another message":d=>{ d.bodyBytes=bytes(hex(d.bodyBytes)===other.body ? vectors.vectors[1].body : other.body); },
    "one bit of the body":d=>{ d.bodyBytes[5]^=1; },
    "one more field in the body":d=>{ d.bodyBytes=more(d.bodyBytes,0x18,1); },
    "one byte less in the body":d=>{ d.bodyBytes=d.bodyBytes.slice(0,-1); },
    "no body":d=>{ d.bodyBytes=new Uint8Array(); },
    "one bit of the fee, the key or the sequence":d=>{ d.authInfoBytes[d.authInfoBytes.length-1]^=1; },
    "one more byte after the fee":d=>{ d.authInfoBytes=more(d.authInfoBytes,0); },
    "no fee":d=>{ d.authInfoBytes=new Uint8Array(); }
  };
  const copied=d=>({...d,bodyBytes:Uint8Array.from(d.bodyBytes),authInfoBytes:Uint8Array.from(d.authInfoBytes)});
  for(const v of vectors.vectors.slice(0,3)){
    for(const [name,change] of Object.entries(ways)) for(const where of ["in place","on a copy"]){
      const {s,pay,told}=await connected(t,{v,amino:false});
      s.change=doc=>{ const own=where==="in place" ? doc : copied(doc); change(own); return own; };
      await pay(v);
      const label=[v.name,name,where].join(", ");
      assert.equal(s.signs,1,label+": "+told(v.kind));
      assert.equal(s.sent.length,0,label+" was sent");
      assert.match(told(v.kind),/^Nothing broadcast\. The signed details changed/,label);
    }
    // A document that reads well once and otherwise after is not the one that leaves.
    for(const field of ["bodyBytes","authInfoBytes"]){
      const {s,pay}=await connected(t,{v,amino:false});
      s.change=doc=>{
        let reads=0;
        const own=copied(doc), good=own[field];
        return Object.defineProperty(own,field,{enumerable:true,get:()=>reads++ ? bytes(field==="bodyBytes" ? vectors.vectors[3].body : v.auth_amino) : good});
      };
      await pay(v);
      assert.deepEqual(s.sent.map(hex),[hex(Buffer.concat([wire(1,Buffer.from(v.body,"hex")),wire(2,Buffer.from(v.auth_direct,"hex")),wire(3,signature)]))],v.name+", "+field);
    }
  }
});

test("Amino prompt left open",async t=>{
  const v=vectors.vectors[1];
  for(const [name,during,why] of [
    ["another version",({s})=>{ s.version=JSON.stringify({script:"sha256-"+"A".repeat(43)+"="}); },/nother version/],
    ["another account",({s})=>{ s.account=A; },/Account changed/],
    ["another extension",({win,provider})=>{ win.keplr={...provider}; },/Reconnect Keplr/],
    ["a lock",({n})=>n.btnLock.onclick(),null],
    ["another miner",({typed})=>{ typed.to="dm1other"; },/Details changed/]]){
    const page=await connected(t,{v});
    page.s.prompt=()=>during(page);
    await page.pay(v);
    assert.deepEqual([page.s.signs,page.s.sent.length],[1,0],name);
    if(why) assert.match(page.told("add"),why,name);
  }
  const page=await connected(t,{v});     // and before the prompt
  page.write(v);
  await page.api.send("review","add");
  page.s.version=JSON.stringify({script:"sha256-"+"A".repeat(43)+"="});
  await page.api.send("confirm","add");
  assert.deepEqual([page.s.signs,page.s.sent.length],[0,0]);
  assert.match(page.told("add"),/nother version/);
});

test("Chain that changes once it was checked",async t=>{
  for(const amino of [false,true]){
    const v=vectors.vectors[1], {s,api,write,told}=await connected(t,{v,amino});
    write(v);
    await api.send("review","add");
    Object.defineProperty(s,"facts",{get(){ s.chain="other"; }});     // the last reading before the signature
    await api.send("confirm","add");
    assert.deepEqual([s.signs,s.sent.length],[0,0]);
    assert.match(told("add"),/Check the signing account and network/);
  }
});

test("Stake messages",async t=>{
  const add=vectors.vectors[1], withdraw=vectors.vectors[2];
  const {s,api,n,write,shown,told}=await connected(t);
  // An amount in DNDR, a balance after, and a fee alone for a withdrawal.
  s.funds="60000000";
  write(add);
  await api.send("review","add");
  assert.deepEqual([shown.add.kind,shown.add.to,shown.add.amount,shown.add.after],["add",add.to,50000000n,9999500n]);
  assert.equal(n.review.hidden,true,"the review of a payment is shown for a stake message");
  await api.send("confirm","send");
  await api.send("confirm","withdraw");
  assert.equal(s.signs,0,"another form confirmed this review");
  assert.equal(shown.add?.to,add.to,"another form took this review away");
  write(withdraw);
  s.funds="1000";
  await api.send("review","withdraw");
  assert.deepEqual([shown.withdraw.amount,shown.withdraw.after,shown.add],[20000000n,500n,null]);
  for(const [funds,amount] of [["0","1"],["500","1"]]){     // the whole of the money is in the stake
    s.funds=funds;
    write(withdraw,amount);
    await api.send("review","withdraw");
    assert.equal(told("withdraw"),"Nothing broadcast. Insufficient DNDR for the network fee.",funds);
  }
  s.funds="50000000";
  write(add);
  await api.send("review","add");
  assert.match(told("add"),/Leave enough DNDR/);
  await api.send("max","add");
  assert.match(told("add"),/Enter an amount/);
  write({...add,to:" "});
  await api.send("review","add");
  assert.match(told("add"),/Choose a miner/);
  for(const amount of ["0","-1","1.0000001","","18446744073709.551616"]){
    s.funds=String(2n**80n);
    write(add,amount);
    await api.send("review","add");
    assert.equal(shown.add,null,"a review of "+amount);
    assert.match(told("add"),/^Nothing broadcast/);
  }
  assert.equal(s.signs,0);
  // What the review states besides the message is read again.
  write(add);
  s.facts={stake:7n};
  await api.send("review","add");
  s.facts={stake:6n};
  await api.send("confirm","add");
  assert.equal(s.signs,0);
  assert.match(told("add"),/Details changed. Check the new review/);
  assert.equal(shown.add.facts.stake,6n);
  await api.send("confirm","add");
  assert.equal(s.signs,1);
  assert.match(n.sendInfo.textContent,/Confirmed/);
  assert.equal(told("add"),"");
});

test("Stake message whose outcome is unknown",async t=>{
  const tab=bookmarks(), v=vectors.vectors[2];
  const {s,n,api,pay,write}=await connected(t,{v,tab});
  s.error=new Error("lost response");
  await pay(v);
  assert.match(n.sendInfo.textContent,/^Outcome unknown/);
  const [row]=JSON.parse(tab.data.get("dendra.wallet.inclusion.v2"));
  assert.deepEqual([row.from,row.kind],[vectors.signer,"withdraw"]);
  write(vectors.vectors[1]);
  n.to.value=A;
  n.amount.value="1";
  for(const kind of ["add","withdraw","send"]) for(const action of ["review","confirm"]) await api.send(action,kind);
  assert.deepEqual([s.signs,s.sent.length],[1,1],"a second transaction while one is pending");
  await n.checkTx.onclick();
  assert.match(n.sendInfo.textContent,/does not show this withdrawal for now.*the stake of your miner/);
  n.dropTx.onclick();
  assert.match(n.sendInfo.textContent,/^Forgotten\. Compare the stake of your miner/);
  // After a reload the page still knows what it was, and a row of an older page is a payment.
  for(const [kind,word] of [["withdraw","withdrawal"],["add","stake deposit"],["send","payment"],[undefined,"payment"],["toString","payment"]]){
    tab.setItem("dendra.wallet.inclusion.v2",JSON.stringify([{from:A,chain:"dendra",hash,kind}]));
    const page=await setup(null,tab);
    await page.local();
    await page.n.checkTx.onclick();
    assert.match(page.n.sendInfo.textContent,new RegExp("does not show this "+word+" for now"));
  }
});

test("Number of a transaction that was forgotten",async t=>{
  const forgotten="dendra.wallet.forgotten.v1", stored=tab=>JSON.parse(tab.data.get(forgotten) || "[]").map(row=>row.sequence);
  for(const v of vectors.vectors.slice(0,3)) for(const refused of [false,true]){
    const what={send:"payment",add:"stake deposit",withdraw:"withdrawal"}[v.kind], label=v.kind+(refused ? ", refused" : ", forgotten");
    const tab=bookmarks(), {s,n,pay,told}=await connected(t,{v,tab});
    const number=(all=s.asked)=>all.map(a=>Number(a.doc.sequence));
    s.sequence=8;
    s.error=refused ? {code:13,codespace:"sdk",log:"no"} : new Error("lost response");
    await pay(v);
    if(!refused){ await n.checkTx.onclick(); n.dropTx.onclick(); }
    assert.deepEqual([number(),stored(tab)],[[8],[8]],label);
    // A lower number: the one that is kept could still be taken after.
    s.error=null;
    s.sequence=7;
    await pay(v);
    assert.deepEqual([number(),s.sent.length],[[8],1],label+": both could leave");
    assert.match(n.sendInfo.textContent,new RegExp("^Nothing was signed\\. This node is behind: your earlier "+what+" can still go through after a new one"),label);
    assert.deepEqual([n.dropTx.hidden,told(v.kind)===(v.kind==="send" ? n.sendInfo.textContent : "")],[true,true],label);
    await n.checkTx.onclick();     // the chain does not know it: this alone does not free the account
    n.dropTx.onclick();
    await pay(v);
    assert.deepEqual([number(),stored(tab)],[[8],[8]],label+": forgotten twice");
    // A higher one: another device, or a node that hides the first. The person says which.
    await n.checkTx.onclick();
    n.dropTx.onclick();
    s.sequence=9;
    await pay(v);
    assert.deepEqual(number(),[8],label+": signed with a higher number");
    assert.match(n.sendInfo.textContent,new RegExp("^Nothing was signed\\. For this node, this account has sent something since your earlier "+what+".*both could go through"),label);
    assert.equal(n.dropTx.hidden,false,label);
    n.dropTx.onclick();
    assert.deepEqual(stored(tab),[9],label);
    await pay(v);
    assert.deepEqual(number(),[8,9],label+": "+n.sendInfo.textContent);
    assert.match(n.sendInfo.textContent,/^Confirmed in block/,label);
    // The chain has shown a transaction with that number: the next one is free.
    assert.deepEqual(stored(tab),[],label);
    s.sequence=10;
    await pay(v);
    assert.deepEqual(number(),[8,9,10],label);
  }
  // The same number is free at once: both cannot be taken. A reload keeps the number, another account has its own.
  const [v]=vectors.vectors, tab=bookmarks(), page=await connected(t,{v,tab});
  page.s.error=new Error("lost response");
  await page.pay(v);
  await page.n.checkTx.onclick();
  page.n.dropTx.onclick();
  const again=await connected(t,{v,tab});
  again.s.sequence=Number(v.sequence)+1;
  await again.pay(v);
  assert.equal(again.s.signs,0,"a reload forgets the number");
  const other=await setup(null,tab);
  other.s.sequence=99;
  await other.local();
  await other.n.btnSend.onclick();
  await other.n.confirmSend.onclick();
  assert.equal(other.s.signs,1,"the number of another account counts: "+other.n.sendInfo.textContent);
  const kept=bookmarks();
  kept.setItem(forgotten,JSON.stringify([{from:vectors.signer,chain:"dendra",hash,kind:"send",sequence:Number(v.sequence)}]));
  const same=await connected(t,{v,tab:kept});
  same.s.error=new Error("lost response");
  await same.pay(v);
  await same.n.checkTx.onclick();
  same.n.dropTx.onclick();
  same.s.error=null;
  await same.pay(v);
  assert.equal(same.s.signs,2,same.n.sendInfo.textContent);
  // The row of an older page has no number: it holds nobody back.
  const old=bookmarks();
  old.setItem("dendra.wallet.inclusion.v2",JSON.stringify([{from:vectors.signer,chain:"dendra",hash,kind:"send"}]));
  const late=await connected(t,{v,tab:old});
  await late.n.checkTx.onclick();
  late.n.dropTx.onclick();
  late.s.sequence=50;
  await late.pay(v);
  assert.equal(late.s.signs,1,late.n.sendInfo.textContent);
});

// ---- authorizations: MsgGrant, MsgRevoke, and MsgExec around one stake message
const ADD="/dendra.jobs.v1.MsgAddStake", UNBOND="/dendra.jobs.v1.MsgUnbondStake", AUTHZ="/cosmos.authz.v1beta1.";
const line=name=>vectors.vectors.find(v=>v.name===name) ?? assert.fail(name);
const aminoOf=v=>JSON.parse(v.sign_amino).msgs;
const text=(field,s)=>s===undefined ? Buffer.alloc(0) : wire(field,Buffer.from(String(s))), num=(field,n)=>n ? Buffer.concat([Buffer.from([field*8]),varint(n)]) : Buffer.alloc(0);
const any=({type,value})=>Buffer.concat([text(1,urls[type] ?? type),wire(2,bytesOf[type]?.(value) ?? text(1,value.msg ?? "x"))]);
const urls={"cosmos-sdk/MsgSend":"/cosmos.bank.v1beta1.MsgSend","cosmos-sdk/MsgGrant":AUTHZ+"MsgGrant","cosmos-sdk/MsgRevoke":AUTHZ+"MsgRevoke","cosmos-sdk/MsgExec":AUTHZ+"MsgExec",
  "cosmos-sdk/GenericAuthorization":AUTHZ+"GenericAuthorization","cosmos-sdk/SendAuthorization":"/cosmos.bank.v1beta1.SendAuthorization"};
// The bytes of an amino message, written here from the .proto files: a bench that asked the library for them could not write a bad one.
const last=(value,...parts)=>Buffer.concat([...parts,text(15,value.other)]);
const stakeBytes=m=>last(m,text(1,m.creator),text(2,m.miner_id),num(3,m.amount));
const bytesOf={[ADD]:stakeBytes,[UNBOND]:stakeBytes,
  "cosmos-sdk/MsgSend":m=>last(m,text(1,m.from_address),text(2,m.to_address),...m.amount.map(c=>wire(3,Buffer.concat([text(1,c.denom),text(2,c.amount)])))),
  "cosmos-sdk/GenericAuthorization":a=>last(a,text(1,a.msg)),
  "cosmos-sdk/MsgGrant":m=>{
    const end=m.grant.expiration, at=/^(.{19})(?:\.(\d+))?Z$/.exec(end) ?? [], seconds=typeof end==="number" ? end : Date.parse(at[1]+"Z")/1000;
    return last(m,text(1,m.granter),text(2,m.grantee),wire(3,Buffer.concat([m.grant.authorization ? wire(1,any(m.grant.authorization)) : Buffer.alloc(0),
      end===undefined ? Buffer.alloc(0) : wire(2,Buffer.concat([num(1,seconds),num(2,Number((at[2] ?? "").padEnd(9,"0")))]))])));
  },
  "cosmos-sdk/MsgRevoke":m=>last(m,text(1,m.granter),text(2,m.grantee),text(3,m.msg_type_url)),
  "cosmos-sdk/MsgExec":m=>last(m,text(1,m.grantee),...m.msgs.map(one=>wire(2,any(one))))};
const bodyOf=(msgs,memo="",...more)=>Uint8Array.from(Buffer.concat([...msgs.map(m=>wire(1,any(m))),memo ? text(2,memo) : Buffer.alloc(0),...more]));
const rfc=n=>new Date(n*1000).toISOString().replace(".000Z","Z");
const NOW=Date.UTC(2027,0,1)/1000, ME=vectors.signer, THIRD=line("both authorizations in one transaction").to, LONG=line("everything taken back, what another page gave included").grants[3].grantee;
const grantTo=(grantee,type,end,granter=ME)=>({type:"cosmos-sdk/MsgGrant",value:{granter,grantee,grant:{authorization:{type:"cosmos-sdk/GenericAuthorization",value:{msg:type}},expiration:end}}});
const revokeOf=(grantee,type,granter=ME)=>({type:"cosmos-sdk/MsgRevoke",value:{granter,grantee,msg_type_url:type}});
const stakeOf=(type,creator,more={})=>({type,value:{creator,miner_id:"dm1x",amount:"5",...more}});
const execOf=(msgs,grantee=ME)=>({type:"cosmos-sdk/MsgExec",value:{grantee,msgs}});
const sendOf=from=>({type:"cosmos-sdk/MsgSend",value:{from_address:from,to_address:A,amount:[{denom:"udndr",amount:"1"}]}});
const altered=(msg,change)=>{ const own=structuredClone(msg); change(own.value); return own; };
const good=grantTo(A,ADD,rfc(NOW+30*DAY));
const allowedDocs={
  "one authorization":[good],"both":[good,grantTo(A,UNBOND,rfc(NOW+30*DAY))],"90 days":[grantTo(A,ADD,rfc(NOW+90*DAY))],"one second":[grantTo(A,ADD,rfc(NOW+1))],
  "one taken back":[revokeOf(A,ADD)],"a type that is not ours, taken back from a long address":[revokeOf(LONG,"/cosmos.bank.v1beta1.MsgSend")],
  "fifty taken back":Array(50).fill(revokeOf(A,ADD)),"stake added for an owner":[execOf([stakeOf(ADD,A)])],"stake asked back for an owner":[execOf([stakeOf(UNBOND,A)])],
  "a payment":[sendOf(ME)],"own stake":[stakeOf(ADD,ME)]
};
const refusedDocs={
  "nothing":[],
  "an authorization to send":[grantTo(A,"/cosmos.bank.v1beta1.MsgSend",rfc(NOW+DAY))],
  "an authorization to change the miner":[grantTo(A,"/dendra.jobs.v1.MsgUpdateMiner",rfc(NOW+DAY))],
  "an authorization to act for another":[grantTo(A,AUTHZ+"MsgExec",rfc(NOW+DAY))],
  "an authorization for nothing":[grantTo(A,"",rfc(NOW+DAY))],
  "a type with a space":[grantTo(A,ADD+" ",rfc(NOW+DAY))],
  "one good type and one bad":[good,grantTo(A,"/dendra.jobs.v1.MsgUpdateMiner",rfc(NOW+30*DAY))],
  "an authorization of another kind":[altered(good,v=>{ v.grant.authorization={type:"cosmos-sdk/SendAuthorization",value:{spend_limit:[]}}; })],
  "another kind that names a good type":[altered(good,v=>{ v.grant.authorization.type="cosmos-sdk/SendAuthorization"; })],
  "no kind at all":[altered(good,v=>{ delete v.grant.authorization; })],
  "no end":[altered(good,v=>{ delete v.grant.expiration; })],
  "an end in the past":[grantTo(A,ADD,rfc(NOW-1))],"an end that is now":[grantTo(A,ADD,rfc(NOW))],
  "an end one second beyond 90 days":[grantTo(A,ADD,rfc(NOW+90*DAY+1))],
  "an end in milliseconds":[grantTo(A,ADD,(NOW+30*DAY)*1000)],
  "an end with a part of a second":[grantTo(A,ADD,"2027-01-02T00:00:00.5Z")],
  "a grantee that is the granter":[grantTo(ME,ADD,rfc(NOW+DAY))],
  "a granter that is not the signer":[grantTo(A,ADD,rfc(NOW+DAY),LONG)],
  "a grantee that is no address":[grantTo(A.slice(0,-1)+"q",ADD,rfc(NOW+DAY))],
  "the same authorization twice":[good,good],
  "two grantees":[good,grantTo(THIRD,UNBOND,rfc(NOW+30*DAY))],
  "two ends":[good,grantTo(A,UNBOND,rfc(NOW+31*DAY))],
  "one given and one taken back":[good,revokeOf(A,UNBOND)],
  "taken back for another granter":[revokeOf(A,ADD,LONG)],"taken back from the signer":[revokeOf(ME,ADD)],"no type taken back":[revokeOf(A,"")],
  "too many taken back":Array(51).fill(revokeOf(A,ADD)),
  "no inner message":[execOf([])],"two inner messages":[execOf([stakeOf(ADD,A),stakeOf(UNBOND,A)])],
  "an inner payment":[execOf([sendOf(A)])],"an inner authorization":[execOf([grantTo(LONG,ADD,rfc(NOW+DAY),A)])],
  "an inner change of the miner":[execOf([{type:"/dendra.jobs.v1.MsgUpdateMiner",value:{creator:A}}])],"an exec in an exec":[execOf([execOf([stakeOf(ADD,A)])])],
  "an inner creator that is the grantee":[execOf([stakeOf(ADD,ME)])],"a grantee that is not the signer":[execOf([stakeOf(ADD,A)],LONG)],
  "an inner creator that is no address":[execOf([stakeOf(ADD,"dendra1x")])],"no inner amount":[execOf([stakeOf(ADD,A,{amount:"0"})])],
  "two for an owner":[execOf([stakeOf(ADD,A)]),execOf([stakeOf(ADD,A)])],"a payment beside it":[execOf([stakeOf(ADD,A)]),sendOf(ME)],
  "two payments":[sendOf(ME),sendOf(ME)],"a payment from another account":[sendOf(A)],"stake of another account":[stakeOf(ADD,A)],
  "a change of the miner":[{type:"/dendra.jobs.v1.MsgUpdateMiner",value:{creator:ME}}],
  "one more field when it is given":[altered(good,v=>{ v.other="1"; })],"one more field in what is given":[altered(good,v=>{ v.grant.authorization.value.other="1"; })],
  "one more field when it is taken back":[altered(revokeOf(A,ADD),v=>{ v.other="1"; })],"one more field around the stake":[altered(execOf([stakeOf(ADD,A)]),v=>{ v.other="1"; })],
  "one more field in the stake":[execOf([stakeOf(ADD,A,{other:"1"})])]
};

test("Bytes of this bench",()=>{
  for(const v of vectors.vectors) assert.equal(hex(bodyOf(aminoOf(v),v.memo)),v.body,v.name);
});

test("Nothing is asked of a key",async t=>{
  const words="abandon ".repeat(11)+"about", bundle=await loadBundle(t);
  for(const way of ["extension, direct","extension, amino","24 words","saved wallet"]){
    const amino=way.endsWith("amino");
    let asked=0, page, source;
    if(way.startsWith("extension")){
      page=await connected(t,{amino});
      const one=async(_,signed)=>{ asked++; return {signed,signature:{signature:signature.toString("base64")}}; };
      source={getAccounts:async()=>[{address:ME}],[amino ? "signAmino" : "signDirect"]:one};
    }else{
      page=await setup(undefined,undefined,bundle,{words:true});
      await page.api.openWallet(words);
      await tick();
      const kept=way==="saved wallet" ? (await page.api.openVault(await page.api.sealVault(words,ME,"walnut-tractor-violet"),"walnut-tractor-violet")).source :
        await bundle.DirectSecp256k1HdWallet.fromMnemonic(words,{prefix:"dendra"});
      source={getAccounts:()=>kept.getAccounts(),signDirect:(...x)=>{ asked++; return kept.signDirect(...x); }};
    }
    assert.equal(page.n.address.textContent,ME,way);
    const ask=(msgs,...more)=>{
      const signer=page.api.checkedSigner(source,()=>{},()=>NOW), auth=Uint8Array.from(Buffer.from(vectors.vectors[0].auth_direct,"hex"));
      return amino ? signer.signAmino(ME,{...JSON.parse(vectors.vectors[0].sign_amino),msgs}) :
        signer.signDirect(ME,{chainId:"dendra",accountNumber:7n,authInfoBytes:auth,bodyBytes:bodyOf(msgs,"",...more)});
    };
    let count=0;
    for(const [name,msgs] of Object.entries(allowedDocs)){
      await assert.doesNotReject(ask(msgs),way+", "+name);
      assert.equal(asked,++count,way+", "+name);
    }
    for(const [name,msgs] of Object.entries(refusedDocs)){
      await assert.rejects(async()=>ask(msgs),Error,way+", "+name);
      assert.equal(asked,count,way+", "+name+": the key was asked");
    }
    if(!amino) for(const [name,more] of [["a time limit",num(3,5)],["an extension",Buffer.concat([varint(1023*8+2),varint(any(good).length),any(good)])]]) await assert.rejects(ask([good],more),/does not sign/,way+", "+name);
    page.s.version="{}";     // the version comes first, whatever the message
    for(const msgs of Object.values(allowedDocs)) await assert.rejects(ask(msgs),/could not check that it is the latest version/,way);
    assert.equal(asked,count,way+": an unknown version asks the key");
  }
});

test("Authorizations that the library refuses",async t=>{
  const {registry,aminoTypes,grantable,messagesOf}=await loadBundle(t);
  assert.deepEqual(grantable,[ADD,UNBOND]);
  assert.ok(Object.isFrozen(grantable));
  const type={given:AUTHZ+"MsgGrant",back:AUTHZ+"MsgRevoke",exec:AUTHZ+"MsgExec"}, end=NOW+DAY;
  const inner={typeUrl:ADD,value:{creator:A,minerId:"dm1x",amount:"5"}};
  const given={granter:ME,grantee:A,type:ADD,end}, back={granter:ME,grantee:A,type:ADD}, exec={grantee:ME,msgs:[inner]};
  const both=(typeUrl,value)=>[()=>registry.encode({typeUrl,value}),()=>aminoTypes.toAmino({typeUrl,value})];
  for(const [typeUrl,value] of [[type.given,given],[type.back,back],[type.exec,exec]]) for(const way of both(typeUrl,value)) way();
  for(const bad of ["/cosmos.bank.v1beta1.MsgSend","/dendra.jobs.v1.MsgUpdateMiner",ADD.slice(1),"",undefined,[ADD]])
    for(const way of both(type.given,{...given,type:bad})) assert.throws(way,/no authorization for that/,String(bad));
  for(const bad of [undefined,null,0,-1,1.5,NaN,"5",end*1000,253402300800]) for(const way of both(type.given,{...given,end:bad})) assert.throws(way,/needs an end/,String(bad));
  for(const way of both(type.given,{...given,grantee:ME})) assert.throws(way,/itself/);
  for(const [typeUrl,value] of [[type.given,given],[type.back,back]]) for(const name of ["granter","grantee"]) for(const bad of ["",undefined,7])
    for(const way of both(typeUrl,{...value,[name]:bad})) assert.throws(way,/needs/,name);
  for(const bad of ["",undefined]) for(const way of both(type.back,{...back,type:bad})) assert.throws(way,/needs/);
  for(const way of both(type.exec,{...exec,grantee:""})) assert.throws(way,/needs/);
  for(const msgs of [[],[inner,inner],undefined,inner,[{...inner,typeUrl:"/cosmos.bank.v1beta1.MsgSend"}],[{...inner,typeUrl:"/dendra.jobs.v1.MsgUpdateMiner"}],[{typeUrl:type.exec,value:exec}]])
    for(const way of both(type.exec,{...exec,msgs})) assert.throws(way,/one stake message/);
  for(const way of both(type.exec,{...exec,msgs:[{...inner,value:{...inner.value,creator:ME}}]})) assert.throws(way,/its own stake/);
  for(const way of both(type.exec,{...exec,msgs:[{...inner,value:{...inner.value,amount:0n}}]})) assert.throws(way,/whole number/);
  // What it reads in a document is what it wrote.
  for(const v of vectors.vectors){
    const direct=messagesOf({bodyBytes:Uint8Array.from(Buffer.from(v.body,"hex"))}), amino=messagesOf(JSON.parse(v.sign_amino));
    for(const read of [direct,amino]) assert.deepEqual(read.map(m=>hex(registry.encode(m))),v.messages,v.name);
  }
  // The same fields in another order: as long, and not what this wallet writes.
  const order=(...parts)=>({bodyBytes:Uint8Array.from(wire(1,Buffer.concat([text(1,type.back),wire(2,Buffer.concat(parts))])))});
  assert.equal(messagesOf(order(text(1,ME),text(2,A),text(3,ADD))).length,1);
  assert.throws(()=>messagesOf(order(text(2,A),text(1,ME),text(3,ADD))),/does not sign/);
  // What is wrong is named by the reader itself, before the comparison.
  const kind=Buffer.from(registry.encode({typeUrl:type.given,value:given})), at=kind.indexOf("GenericAuthorization"), other=Uint8Array.from(kind);
  other.set(Buffer.from("AnotherAuthorization"),at);
  assert.throws(()=>registry.decode({typeUrl:type.given,value:other}),/authorization of that kind/);
  assert.throws(()=>aminoTypes.fromAmino(altered(good,v=>{ v.grant.authorization.type="cosmos-sdk/SendAuthorization"; })),/authorization of that kind/);
  assert.throws(()=>registry.decode({typeUrl:ADD,value:Uint8Array.from(Buffer.concat([text(1,A),text(2,"dm1x"),num(3,5),num(4,1)]))}),/does not know/);
  assert.throws(()=>messagesOf({bodyBytes:Uint8Array.of(1)}));
  assert.throws(()=>messagesOf({}));
  assert.throws(()=>messagesOf({msgs:{0:good}}));
});

test("Authorizations that the page refuses",async t=>{
  const {api}=await setup(undefined,undefined,await loadBundle(t)), check=(msgs,now=NOW)=>api.checkMessages(msgs,ME,now);
  const given=(more={})=>({typeUrl:AUTHZ+"MsgGrant",value:{granter:ME,grantee:A,type:ADD,end:NOW+DAY,...more}}), back=(more={})=>({typeUrl:AUTHZ+"MsgRevoke",value:{granter:ME,grantee:A,type:ADD,...more}});
  const inner=(typeUrl=ADD,creator=A)=>({typeUrl,value:{creator,minerId:"dm1x",amount:"5"}}), exec=(msgs=[inner()],grantee=ME)=>({typeUrl:AUTHZ+"MsgExec",value:{grantee,msgs}});
  for(const msgs of [[given()],[given(),given({type:UNBOND})],[given({end:NOW+90*DAY})],[back()],Array(50).fill(back({grantee:LONG,type:"/a.B"})),[exec()],[exec([inner(UNBOND)])]]) check(msgs);
  for(const [name,msgs,why] of [
    ["nothing",[],/together/],["two kinds",[given(),back()],/together/],["51",Array(51).fill(back()),/together/],["two exec",[exec(),exec()],/together/],["three",[given(),given({type:UNBOND}),given()],/together/],
    ["another granter",[given({granter:A,grantee:LONG})],/account that is open/],["another granter, back",[back({granter:A})],/account that is open/],["another grantee",[exec([inner()],LONG)],/account that is open/],
    ["a second granter",[back(),back({granter:A})],/account that is open/],
    ["a type",[given({type:"/dendra.jobs.v1.MsgUpdateMiner"})],/does not give that authorization/],["twice",[given(),given()],/does not give that authorization/],
    ["an address",[given({grantee:A.slice(0,-1)+"q"})],/full Dendra address/],["a long address",[given({grantee:LONG})],/full Dendra address/],["itself",[given({grantee:ME})],/another account/],
    ["itself, back",[back({grantee:ME})],/another account/],["two grantees",[given(),given({type:UNBOND,grantee:THIRD})],/one account and one end/],["two ends",[given(),given({type:UNBOND,end:NOW+2*DAY})],/one account and one end/],
    ...[undefined,NOW,NOW-1,NOW+90*DAY+1,(NOW+DAY)*1000].map(end=>["end "+end,[given({end})],/at most 90 days/]),
    ["no inner",[exec([])],/for another account/],["two inner",[exec([inner(),inner()])],/for another account/],["inner type",[exec([inner("/dendra.jobs.v1.MsgUpdateMiner")])],/for another account/],
    ["own stake",[exec([inner(ADD,ME)])],/another account/],["owner",[exec([inner(ADD,"dendra1x")])],/full Dendra address/]]) assert.throws(()=>check(msgs),why,name);
  for(const now of [undefined,NaN]) assert.throws(()=>api.checkMessages([given()],ME,now),/at most 90 days/,"no date of the chain");
});

// The stub extension changes each field in turn. The same change is made on both forms of the document.
const authzChanges={
  type:m=>{ const v=m.value; if(v.grant) v.grant.authorization.value.msg="/dendra.jobs.v1.MsgUpdateMiner"; else if(v.msgs) v.msgs[0].type=v.msgs[0].type===ADD ? UNBOND : ADD; else v.msg_type_url="/dendra.jobs.v1.MsgOther"; },
  end:m=>{ if(!m.value.grant) return false; m.value.grant.expiration="2099-01-01T00:00:00Z"; },
  "no end":m=>{ if(!m.value.grant) return false; delete m.value.grant.expiration; },
  granter:m=>{ if(!m.value.granter) return false; m.value.granter=LONG; },
  grantee:m=>{ m.value.grantee=m.value.grantee===LONG ? THIRD : LONG; },
  "inner amount":m=>{ if(!m.value.msgs) return false; m.value.msgs[0].value.amount="4"; },
  "inner miner":m=>{ if(!m.value.msgs) return false; m.value.msgs[0].value.miner_id="dm1other"; },
  "inner creator":m=>{ if(!m.value.msgs) return false; m.value.msgs[0].value.creator=LONG; },
  "one more inner message":m=>{ if(!m.value.msgs) return false; m.value.msgs.push(structuredClone(m.value.msgs[0])); },
  "one more message":(m,all)=>{ all.push(structuredClone(m)); },
  "one more field":m=>{ m.value.other="1"; },
  "one more field inside":m=>{ const v=m.value; if(!v.grant && !v.msgs) return false; (v.grant ? v.grant.authorization.value : v.msgs[0].value).other="1"; }
};
const authzLines=vectors.vectors.filter(v=>["grant","revoke","addFor","withdrawFor"].includes(v.kind));
test("Authorization that comes back changed",async t=>{
  let tried=0;
  for(const v of authzLines) for(const [name,change] of Object.entries(authzChanges)) for(const amino of [false,true]) for(const where of ["in place","on a copy"]){
    const msgs=aminoOf(v), at=msgs.length-1;     // the last message: the first is not the only one that is compared
    if(change(msgs[at],msgs)===false) continue;
    const {s,pay,told}=await connected(t,{v,amino});
    s.change=doc=>{
      const own=where==="in place" ? doc : amino ? clone(doc) : {...doc};
      if(amino) own.msgs=msgs; else own.bodyBytes=bodyOf(msgs,v.memo);
      return own;
    };
    await pay(v);
    const label=[v.name,name,amino ? "amino" : "direct",where].join(", ");
    assert.equal(s.signs,1,label+": "+told(v.kind));
    assert.equal(s.sent.length,0,label+" was sent");
    assert.match(told(v.kind),/^Nothing broadcast\. The signed details changed/,label);
    tried++;
  }
  assert.ok(tried>200,"only "+tried);
});

test("Review of an authorization",async t=>{
  const v=line("both authorizations in one transaction"), end=Number(v.end), start=end-30*DAY;
  const {s,n,api,typed,write,shown,told}=await connected(t,{v}), ask=action=>api.send(action,"grant");
  s.funds="1000";
  write(v);
  await ask("review");
  assert.deepEqual([shown.grant.kind,shown.grant.to,shown.grant.more.end,shown.grant.more.types,shown.grant.amount,shown.grant.after],["grant",v.to,end,v.types,null,750n]);
  assert.equal(n.review.hidden,true,"the review of a payment is shown for an authorization");
  // Blocks go on: the end that was read is the one that is signed, even when another node is a little behind.
  for(const [days,later] of [[30,3*DAY],[90,-6]]){
    typed.days=days;
    s.time=start;
    await ask("review");
    const read=shown.grant.more.end;
    assert.equal(read,start+days*DAY);
    s.time=start+later;
    const before=s.signs;
    await ask("confirm");
    assert.equal(s.signs,before+1,told("grant")+n.sendInfo.textContent);
    for(let i=0;i<20;i++) await tick();     // the cards are read again: no miner is found here, which closes the form
    assert.deepEqual([...new Set(s.asked.at(-1).doc.msgs.map(m=>m.value.grant.expiration))],[rfc(read)]);
  }
  assert.match(n.sendInfo.textContent,/^Authorization given, in block 70\. /);
  assert.equal(n.sendTitle.textContent,"Your request to authorize");
  // Another length, another list or another account asks for a new review, and a second review starts from the last block.
  const signs=s.signs;
  for(const change of [{days:7},{types:[UNBOND]},{to:A}]){
    write(v);
    await ask("review");
    Object.assign(typed,change);
    await ask("confirm");
    assert.match(told("grant"),/Details changed\. Check the new review/,JSON.stringify(change));
    assert.equal(shown.grant.more.end,start+(change.days ?? 30)*DAY);
  }
  write(v);
  await ask("review");
  s.time=start+DAY;
  await ask("review");
  assert.equal(shown.grant.more.end,end+DAY);
  // An end that has passed while the review was open.
  write(v);
  await ask("review");
  s.time=end;
  await ask("confirm");
  assert.match(told("grant"),/at most 90 days/);
  for(const [change,why] of [[{days:0},/7, 30 or 90 days/],[{days:91},/7, 30 or 90 days/],[{days:undefined},/7, 30 or 90 days/],[{days:"30"},/7, 30 or 90 days/],[{types:[]},/Choose what/],[{types:["/cosmos.bank.v1beta1.MsgSend"]},/does not give that/],
    [{to:ME},/another account/],[{to:"dendra1x"},/full Dendra address/],[{to:""},/full Dendra address/]]){
    write(v);
    Object.assign(typed,change);
    await ask("review");
    assert.equal(shown.grant,null,JSON.stringify(change));
    assert.match(told("grant"),why,JSON.stringify(change));
  }
  // The date comes from the chain. One that cannot be read, or that is well ahead of this device, gives no review.
  for(const [time,why] of [[0,/date of the last block could not be read/],[CLOCK+DAY+60,/later date than this device/]]){
    write(v);
    s.time=time;
    await ask("review");
    assert.equal(shown.grant,null);
    assert.match(told("grant"),why);
  }
  write(v);
  s.funds="0";
  await ask("review");
  assert.match(told("grant"),/Insufficient DNDR for the network fee/);
  assert.equal(s.signs,signs,"signed without the confirmation of what is on the screen");
});

// A saved wallet that is open still asks for its password each time it authorizes an account, and for nothing else.
test("Password of an authorization",async t=>{
  const words="abandon ".repeat(11)+"about", secret="walnut-tractor-violet", bundle=await loadBundle(t), vaultKey="dendra.wallet.vault.v1";
  const open=async keep=>{
    const store=bookmarks(), page=await setup(store,undefined,bundle,{words:true,origin:"https://wallet.dendranetwork.com"}), {api,s}=page, said={}, shown={};
    Object.assign(s,{funds:"100000",fee:"250",gas:"100000",sequence:1,accountNumber:7,sent:[],known:true,time:Math.floor(Date.now()/1000)});
    await api.openWallet(words);
    if(keep){ store.setItem(vaultKey,await api.sealVault(words,ME,secret)); api.holdVault(store.getItem(vaultKey),ME); }
    const typed={grant:{to:A,types:[ADD],days:30},revoke:{to:"",grants:[{grantee:A,type:ADD}]},addFor:{to:"dm1x",amount:"1",owner:A}};
    for(const kind of Object.keys(typed)) api.forms[kind]={draft:()=>({amount:"",memo:"",...typed[kind]}),say:text=>{ said[kind]=text; },draw:review=>{ shown[kind]=review; },focus(){}};
    api.forms.withdrawFor=api.forms.addFor;     // one form for both, as in the page
    return {...page,store,said,shown,give:async password=>{
      let taken=0;
      api.forms.grant.password=password===undefined ? undefined : ()=>{ taken++; return password; };
      await api.send("review","grant");
      assert.equal(taken,0,"a review asks for the password");
      assert.equal(shown.grant?.kind,"grant",said.grant);
      await api.send("confirm","grant");
      return taken;
    }};
  };
  const page=await open(true), {s,said,give}=page;
  for(const [password,why] of [[undefined,/^Nothing broadcast\. Enter the password of this wallet/],["",/Enter the password of this wallet/],["walnut-tractor-viole",/This password does not open the saved wallet/]]){
    await give(password);
    assert.match(said.grant,why);
    assert.equal(s.sent.length,0,String(password));
    assert.equal(page.shown.grant?.kind,"grant","the review is gone, and the password field with it");
  }
  let taken=0;
  page.api.forms.grant.password=()=>{ taken++; return secret; };
  await page.api.send("confirm","grant");     // the review that stayed
  assert.deepEqual([taken,s.sent.length],[1,1],said.grant);
  while(/^Reading/.test(page.n.grantsStatus.textContent)) await new Promise(setImmediate);     // the card is read again, and takes a review away
  assert.ok(!JSON.stringify(page.shown,(_,v)=>typeof v==="bigint" ? String(v) : v).includes(secret),"the review holds the password");
  assert.ok(![...page.store.data.values()].join().includes(secret),"the password is stored");
  await give("");     // the one before opened nothing for this one
  assert.equal(s.sent.length,1);
  for(const kind of ["revoke","addFor"]){
    await page.api.send("review",kind);
    await page.api.send("confirm",kind);
    assert.equal(s.sent.length,kind==="revoke" ? 2 : 3,said[kind]);
  }
  // Removed in another tab while the password was read.
  const gone=await open(true);
  gone.api.forms.grant.password=undefined;
  await gone.api.send("review","grant");
  gone.api.forms.grant.password=()=>{ const real=gone.store.getItem(vaultKey); setImmediate(()=>gone.store.removeItem(vaultKey)); assert.ok(real); return secret; };
  await gone.api.send("confirm","grant");
  assert.equal(gone.s.sent.length,0,"signed for a wallet that was removed");
  // Not kept on this device: there is no password.
  const words24=await open(false);
  await words24.give(undefined);
  assert.equal(words24.s.sent.length,1,words24.said.grant);
});

test("Authorizations taken back, and the stake of an owner",async t=>{
  const back=line("everything taken back, what another page gave included"), first=await connected(t,{v:back});
  first.write(back);
  await first.api.send("review","revoke");
  assert.deepEqual([first.shown.revoke.msgs.length,first.shown.revoke.amount],[4,null]);
  first.typed.grants=back.grants.slice(0,3);
  await first.api.send("confirm","revoke");
  assert.equal(first.s.signs,0,"another list than the one that was read");
  first.typed.grants=Array(51).fill(back.grants[0]);
  await first.api.send("review","revoke");
  assert.match(first.told("revoke"),/together/);
  first.typed.grants=[];
  await first.api.send("review","revoke");
  assert.match(first.told("revoke"),/^Nothing broadcast\. Nothing to take back/);
  // The balance of this account pays the fee and nothing else: the amount is the owner's.
  const add=line("stake added to the miner of an owner"), {s,api,typed,write,shown,told}=await connected(t,{v:add});
  s.funds="1000";
  for(const v of [add,line("stake of an owner asked back")]){
    write(v);
    await api.send("review",v.kind);
    assert.deepEqual([shown[v.kind].amount,shown[v.kind].after,shown[v.kind].more.owner],[BigInt(v.amount),1000n-BigInt(s.fee),A]);
    typed.owner=THIRD;
    await api.send("confirm",v.kind);
    assert.match(told(v.kind),/Details changed\. Check the new review/);
    for(const [owner,why] of [[ME,/another account/],["dendra1x",/full Dendra address/],["",/full Dendra address/]]){
      typed.owner=owner;
      await api.send("review",v.kind);
      assert.match(told(v.kind),why);
    }
    write({...v,to:" "});
    await api.send("review",v.kind);
    assert.match(told(v.kind),/Choose a miner/);
    await api.send("max",v.kind);
    assert.match(told(v.kind),/Choose a miner/);
  }
  assert.equal(s.signs,0);
});

// The simulation leaves out the check of the signature, about 16,000 gas. An authorization taken back is so small that the usual
// margin does not cover it: simulated at 39,161, it used 55,198 on a disposable chain and failed at 54,826.
test("Gas of an authorization",async t=>{
  for(const v of authzLines){
    const {s,pay,told}=await connected(t,{v});
    s.simulated=39161;
    await pay(v);
    assert.equal(s.signs,1,told(v.kind));
    assert.ok(Number(s.asked[0].doc.fee.gas)>=55198*1.1,v.name+", "+s.asked[0].doc.fee.gas);
  }
  const {s,pay}=await connected(t);
  s.simulated=100000;
  await pay(vectors.vectors[0]);
  assert.equal(s.asked[0].doc.fee.gas,"140000","a payment keeps the margin of the library");
});

test("Authorization prompt left open",async t=>{
  const old=JSON.stringify({script:"sha256-"+"A".repeat(43)+"="});
  for(const v of authzLines) for(const amino of [false,true]){
    const label=v.name+(amino ? ", amino" : ", direct"), page=await connected(t,{v,amino});
    page.write(v);
    await page.api.send("review",v.kind);
    page.s.version=old;
    await page.api.send("confirm",v.kind);
    assert.deepEqual([page.s.signs,page.s.sent.length],[0,0],label);
    assert.match(page.told(v.kind),/nother version/,label);
    for(const [during,why] of [[({s})=>{ s.version=old; },/nother version/],[({s})=>{ s.account=A; },/Account changed/],[({typed})=>{ if(typed.grants) typed.grants=[]; else if(typed.days) typed.days=7; else typed.owner=ME; },/Details changed/]]){
      const open=await connected(t,{v,amino});
      open.s.prompt=()=>during(open);
      await open.pay(v);
      assert.deepEqual([open.s.signs,open.s.sent.length],[1,0],label);
      assert.match(open.told(v.kind),why,label);
    }
  }
});

test("Authorization whose outcome is unknown",async t=>{
  for(const [v,what,trace] of [[authzLines[0],"request to authorize","list of your authorizations"],[line("an authorization taken back"),"request to take back","list of your authorizations"],
    [line("stake added to the miner of an owner"),"stake deposit","stake of that miner"],[line("stake of an owner asked back"),"withdrawal","stake of that miner"]]){
    const tab=bookmarks(), {s,n,pay}=await connected(t,{v,tab});
    s.error=new Error("lost response");
    await pay(v);
    assert.match(n.sendInfo.textContent,/^Outcome unknown/);
    assert.equal(n.stakeWaitingText.textContent,"Your "+what+" is still waiting for an answer.");
    assert.equal(JSON.parse(tab.data.get("dendra.wallet.inclusion.v2"))[0].kind,v.kind);
    await n.checkTx.onclick();
    assert.match(n.sendInfo.textContent,new RegExp("does not show this "+what+" for now.*If the "+trace+" did not change either"));
    assert.equal(n.dropTx.textContent,"Forget this "+what);
    n.dropTx.onclick();
    assert.match(n.sendInfo.textContent,new RegExp("^Forgotten\\. Compare the "+trace));
    const page=await connected(t,{v});
    page.s.error=new Error("lost response");
    await page.pay(v);
    page.s.inclusion={height:72,hash:createHash("sha256").update(page.s.sent[0]).digest("hex").toUpperCase(),code:5,rawLog:"other"};
    await page.n.checkTx.onclick();
    assert.match(page.n.sendInfo.textContent,v.kind==="grant" ? /No authorization was given\. The network fee was paid/ : v.kind==="revoke" ? /No authorization was taken back\. The network fee was paid/ : /The stake did not move\. The network fee was paid/);
  }
});
