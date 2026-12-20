import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createHash } from "node:crypto";

const read=path=>readFileSync(new URL(path,import.meta.url),"utf8");
const html=read("../web/index.html");
const moduleText=html.split('<script type="module">')[1].split("</script>")[0];
const A="dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqfymn3t";
const B="dendra19rl4cm2hmr8afy4kldpxz3fka4jguq0ax8k3fr";
const txBytes=Uint8Array.of(12,34,56);
const hash=createHash("sha256").update(txBytes).digest("hex").toUpperCase();
const tick=()=>new Promise(resolve=>setImmediate(resolve));

class Element {
  value="";
  textContent="";
  children=[];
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
  replaceChildren(){ this.children=[]; }
  get childElementCount(){ return this.children.length; }
  getContext(){ return {fillRect(){}}; }
  setAttribute(){}
  focus(){}
  remove(){}
}

async function setup(storage,tab){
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
  win.sessionStorage=tab;
  const document={getElementById:id=>nodes[id],querySelector:()=>null,
    createElement:()=>new Element(),body:new Element()};
  const state={funds:"2000000",fee:"250",chain:"dendra",broadcasts:0,signs:0,posts:0,account:A,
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
    getAccount:async()=>null,
    getBalance:async()=>({denom:"udndr",amount:await state.funds}),
    getTx:async()=>state.inclusion,
    disconnect(){}
  };
  const library={
    DirectSecp256k1HdWallet:{fromMnemonic:async()=>source,generate:async()=>state.generation},
    GasPrice:{fromString:s=>s},
    StargateClient:{connect:async()=>chain},
    SigningStargateClient:{connectWithSigner:async(_,signer)=>({
      ...chain,
      calculateFeeForTransaction:async()=>({amount:[{denom:"udndr",amount:state.fee}],gas:"100000"}),
      async signAndBroadcast(from,msgs,fee,memo){
        state.last={from,msgs,fee,memo};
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
  const fetch=async(url,params)=>{
    if(params?.method==="POST") state.posts++;
    const json=async()=>{
      if(url.startsWith("./chain-registry/")) return JSON.parse(read("../web/"+url));
      if(url.endsWith("/status")) return {result:{node_info:{network:state.chain}}};
      if(url.endsWith("/node_info")) return {default_node_info:{network:state.chain}};
      if(url.includes("/txs?")) return {tx_responses:[],total:"0"};
      throw new Error("No fixture");
    };
    return {ok:true,json};
  };
  const provider={
    getChainInfosWithoutEndpoints:async()=>state.known ? [{chainId:"dendra"}] : [],
    experimentalSuggestChain:async c=>state.requests.push("add "+c.chainId),
    enable:async id=>{ state.requests.push("enable "+id); if(state.locked) throw new Error(); },
    getOfflineSigner:()=>source
  };
  const env={document,window:win,addEventListener:win.addEventListener.bind(win),fetch,
    setTimeout:()=>{},navigator:{clipboard:{writeText:async text=>state.copies.push(text)}},
    load:async name=>name.includes("cosmjs") ? library : {}};
  const AsyncFunction=Object.getPrototypeOf(async()=>{}).constructor;
  const run=new AsyncFunction(...Object.keys(env),'"use strict";\n'+moduleText.replaceAll("await import(","await load(")+
    "\nreturn {validAddress,toMicro,toDisplay,addressQR,activityReader,transferRows,refreshBalance,openWallet};");
  const api=await run(...Object.values(env));
  await tick();
  const local=async()=>{ await api.openWallet(); await tick(); nodes.to.value=B; nodes.amount.value="1"; };
  return {api,n:nodes,s:state,win,provider,local};
}

test("Mirror",async()=>{
  assert.equal(html,read("../../sites/app/wallet/index.html"));
  await setup();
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

test("Bundle",async t=>{
  if(!("self" in globalThis)){
    globalThis.self=globalThis;
    t.after(()=>{ delete globalThis.self; });
  }
  const { SigningStargateClient,GasPrice }=await import("../web/vendor/cosmjs-0.39.0.js");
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
  const headers=read("../../sites/app/_headers");
  const script=moduleText.replaceAll("\r\n","\n");
  for(const path of ["/wallet/","/wallet/*"]){
    const rule=headers.split("\n"+path.trim()+"\n")[1].split("\n")[0];
    for(const text of [script,script.replaceAll("\n","\r\n")]){
      const digest=createHash("sha256").update(text).digest("base64");
      assert.ok(rule.includes("'sha256-"+digest+"'"));
    }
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
  assert.equal(n.walletList.children[0].children[0].textContent,"Savings A");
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
  assert.deepEqual(rows,[{from:A,chain:"dendra",hash}]);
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
