import { useMemo, useRef, useState } from "react"

const WORDS=["rizz","skibidi","gyatt","sigma","ohio","aura","delulu","bussin","yeet","sus","based","slay","drip","mewing","goated","bet"]
const enc=new TextEncoder(), dec=new TextDecoder()
const MAX_FILE_BYTES=64*1024*1024
type Rec={id:string;key:string;value:string}
function encodeBrainrot(bytes:Uint8Array){const out:string[]=[];for(const b of bytes){out.push(WORDS[b>>4],WORDS[b&15])}return out.join(" ")+"\n"}
function decodeBrainrot(text:string){const toks=text.trim().split(/\s+/).filter(Boolean);if(!toks.length)throw new Error("File is empty.");if(toks.length%2)throw new Error("Odd token count. File is damaged or not V1.");const bytes=new Uint8Array(toks.length/2);for(let i=0;i<toks.length;i+=2){const hi=WORDS.indexOf(toks[i]),lo=WORDS.indexOf(toks[i+1]);if(hi<0||lo<0)throw new Error("Unknown word at token "+(i+1)+". Not a V1 file.");bytes[i/2]=(hi<<4)|lo}return bytes}
async function derive(pass:string,salt:Uint8Array){const base=await crypto.subtle.importKey("raw",enc.encode(pass),"PBKDF2",false,["deriveKey"]);return crypto.subtle.deriveKey({name:"PBKDF2",salt:salt as BufferSource,iterations:600000,hash:"SHA-256"},base,{name:"AES-GCM",length:256},false,["encrypt","decrypt"])}
async function encryptProject(project:unknown,pass:string){const salt=crypto.getRandomValues(new Uint8Array(16)),nonce=crypto.getRandomValues(new Uint8Array(12));const header=new Uint8Array(36);header.set(enc.encode("RIZZ"));header[4]=1;header[5]=1;header.set(salt,8);header.set(nonce,24);const key=await derive(pass,salt);const ct=new Uint8Array(await crypto.subtle.encrypt({name:"AES-GCM",iv:nonce as BufferSource,additionalData:header as BufferSource},key,enc.encode(JSON.stringify(project))));const env=new Uint8Array(36+ct.length);env.set(header);env.set(ct,36);return encodeBrainrot(env)}
async function decryptEnvelope(env:Uint8Array,pass:string){const header=env.slice(0,36),salt=env.slice(8,24),nonce=env.slice(24,36);const key=await derive(pass,salt);let pt:ArrayBuffer;try{pt=await crypto.subtle.decrypt({name:"AES-GCM",iv:nonce as BufferSource,additionalData:header as BufferSource},key,env.slice(36) as BufferSource)}catch{throw new Error("Authentication failed. Wrong passphrase or damaged file. The two cannot be told apart.")}try{return JSON.parse(dec.decode(pt))}catch{throw new Error("Decrypted payload is not valid JSON.")}}
function isObj(x:unknown):x is Record<string,any>{return typeof x==="object"&&x!==null&&!Array.isArray(x)}
function validateProject(p:any,lines:string[]){
 if(!isObj(p))throw new Error("Project payload is not a JSON object.")
 if(p.version===2)throw new Error("This is a V2 manifest. The full V2 project is a directory and cannot be verified from one file here.")
 if(p.version!==1)throw new Error("Unsupported project version: "+String(p.version)+".")
 const allowed=new Set(["version","projectId","name","createdAt","lobbies","events","sync"])
 const unknown=Object.keys(p).filter(k=>!allowed.has(k))
 if(unknown.length)throw new Error("Unknown project fields: "+unknown.join(", ")+".")
 if(typeof p.name!=="string"||!p.name.trim())throw new Error("Project name is missing or blank.")
 if(typeof p.createdAt!=="string"||Number.isNaN(Date.parse(p.createdAt)))throw new Error("Project createdAt is not a valid timestamp.")
 const lobbies=p.lobbies??{}
 if(!isObj(lobbies))throw new Error("Project lobbies is not an object.")
 let count=0
 for(const [id,lobby] of Object.entries(lobbies)){
  if(!isObj(lobby))throw new Error("Lobby "+id+" is not an object.")
  if(lobby.id!==id)throw new Error("Lobby "+id+" has a mismatched id field.")
  const yaps=lobby.yaps??{}
  if(!isObj(yaps))throw new Error("Lobby "+id+" yaps is not an object.")
  count+=Object.keys(yaps).length
 }
 if(p.events!==undefined&&!Array.isArray(p.events))throw new Error("Project events is not an array.")
 lines.push("Project: "+p.name+", "+Object.keys(lobbies).length+" lobbies, "+count+" records, "+(Array.isArray(p.events)?p.events.length:0)+" events.")
 if(p.sync!==undefined){lines.push("Sync extension present. Outer envelope verified; sync signatures are not verified in browser.");lines.push("Verdict: envelope sound, full project verdict withheld until sync checks run in the Doctor tool.")}
 else lines.push("Verdict: sound V1 file.")
}

const TABS=[["play","Live playground"],["doctor","Doctor"],["sync","Sync conflict"]] as const
type Tab=typeof TABS[number][0]

export default function Peak(){
 const [tab,setTab]=useState<Tab>("play")
 const tabRefs=useRef<Array<HTMLButtonElement|null>>([])
 function onTabKey(e:React.KeyboardEvent,i:number){
  let n:number|null=null
  if(e.key==="ArrowRight")n=(i+1)%TABS.length
  else if(e.key==="ArrowLeft")n=(i+TABS.length-1)%TABS.length
  else if(e.key==="Home")n=0
  else if(e.key==="End")n=TABS.length-1
  if(n!==null){e.preventDefault();setTab(TABS[n][0]);tabRefs.current[n]?.focus()}
 }
 const [records,setRecords]=useState<Rec[]>([{id:"seed-ada",key:"ada",value:"Ada Lovelace"},{id:"seed-grace",key:"grace",value:"Grace Hopper"}])
 const [k,setK]=useState(""),[v,setV]=useState(""),[q,setQ]=useState(""),[pass,setPass]=useState(""),[busy,setBusy]=useState(""),[msg,setMsg]=useState(""),[err,setErr]=useState(false)
 const shown=useMemo(()=>records.filter(r=>(r.key+" "+r.value).toLowerCase().includes(q.trim().toLowerCase())),[records,q])
 function say(text:string,isErr=false){setMsg(text);setErr(isErr)}
 function addRecord(e:React.FormEvent){
  e.preventDefault()
  const key=k.trim(),value=v.trim()
  if(!key)return say("Enter a record key first.",true)
  if(!value)return say("Enter a record value first.",true)
  if(key.length>128)return say("Key is too long. Keep it at 128 characters or less.",true)
  if(value.length>2000)return say("Value is too long. Keep it at 2000 characters or less.",true)
  if(records.length>=200)return say("Playground limit reached at 200 records.",true)
  if(records.some(r=>r.key.toLowerCase()===key.toLowerCase()))return say("A record with key "+key+" already exists. Delete it first or pick another key.",true)
  const id=typeof crypto.randomUUID==="function"?crypto.randomUUID():"rec-"+Date.now()+"-"+records.length
  setRecords([...records,{id,key,value}]);setK("");setV("");say("Record "+key+" added.")
 }
 async function download(){
  if(pass.length<8)return say("Use a passphrase of at least 8 characters. Short passphrases are easy to guess.",true)
  setBusy("Encrypting with PBKDF2 600000 rounds")
  try{
   const now=new Date().toISOString();const yaps:Record<string,unknown>={}
   records.forEach(r=>yaps[r.id]={key:r.key,value:r.value})
   const project={version:1,projectId:"playground",name:"Playground",createdAt:now,lobbies:{main:{id:"main",name:"Main",createdAt:now,yaps}}}
   const text=await encryptProject(project,pass)
   const url=URL.createObjectURL(new Blob([text],{type:"text/plain"}))
   const a=document.createElement("a");a.href=url;a.download="playground.rizz";document.body.appendChild(a);a.click();a.remove()
   setTimeout(()=>URL.revokeObjectURL(url),4000)
   say("Downloaded a real V1 .rizz file with "+records.length+" records. Open it with the Doctor tab or an SDK.")
  }catch{say("Encryption failed in this browser.",true)}
  finally{setBusy("")}
 }
 const [docPass,setDocPass]=useState(""),[report,setReport]=useState<string[]>([]),fileRef=useRef<HTMLInputElement>(null),[docFile,setDocFile]=useState<File|null>(null),[docBusy,setDocBusy]=useState(false),[drag,setDrag]=useState(false)
 async function runDoctor(file:File){
  setDocFile(file);setDocBusy(true)
  const lines:string[]=[]
  try{
   if(file.size===0)throw new Error("File is empty.")
   if(file.size>MAX_FILE_BYTES)throw new Error("File is larger than the 64 MiB V1 limit.")
   lines.push("File: "+file.name+", "+file.size.toLocaleString()+" bytes. Read locally, never uploaded.")
   if(!/\.rizz$/i.test(file.name))lines.push("Warning: name does not end in .rizz. Checking contents anyway.")
   const env=decodeBrainrot(await file.text())
   lines.push("Brainrot decoding: ok, "+env.length.toLocaleString()+" envelope bytes.")
   if(env.length<52)throw new Error("Envelope shorter than 52 bytes.")
   const magic=dec.decode(env.slice(0,4))
   lines.push("Magic: "+magic+(magic==="RIZZ"?" ok":" FAIL"))
   if(magic!=="RIZZ")throw new Error("Bad magic. Not a Rizzbase envelope.")
   lines.push("Container version: "+env[4]+", key derivation: "+env[5]+(env[4]===1&&env[5]===1?" ok":" unsupported"))
   if(env[4]!==1||env[5]!==1)throw new Error("Only V1 is verified here. V2 projects are directories and need the Doctor tool.")
   if(env[6]||env[7])throw new Error("Reserved header bytes must be zero.")
   lines.push("Header: ok. Salt and nonce present.")
   if(!docPass){lines.push("Enter the passphrase, then press Verify file to check authentication and contents.");setReport(lines);return}
   const project=await decryptEnvelope(env,docPass)
   lines.push("AES 256 GCM authentication: ok. Passphrase is correct and ciphertext is intact.")
   validateProject(project,lines)
  }catch(e:any){lines.push("Verdict: failed. "+(e?.message||"Could not verify this file."))}
  finally{setDocBusy(false)}
  setReport(lines)
 }
 function pickFiles(files:FileList|null){
  if(!files||!files.length)return
  if(files.length>1)setReport(["Only the first file was checked. Drop one file at a time."])
  runDoctor(files[0])
 }
 const [step,setStep]=useState(0),[laptop,setLaptop]=useState("Launch Friday"),[phone,setPhone]=useState("Launch Friday"),[kept,setKept]=useState(""),[syncMsg,setSyncMsg]=useState("")
 function goOffline(){setPhone("Launch Monday");setStep(1);setSyncMsg("Both devices are offline. Edit either value, then reconnect.")}
 function reconnect(){
  if(!laptop.trim()||!phone.trim()){setSyncMsg("Both values need text before reconnecting.");return}
  if(laptop.trim()===phone.trim()){setKept(laptop.trim());setStep(3);setSyncMsg("Both devices agree. No conflict copy needed.")}
  else{setStep(2);setSyncMsg("Conflict found. Both copies are kept.")}
 }
 function keep(value:string){setLaptop(value);setPhone(value);setKept(value);setStep(3);setSyncMsg("Merged by you. Final value: "+value)}
 function resetSync(){setStep(0);setLaptop("Launch Friday");setPhone("Launch Friday");setKept("");setSyncMsg("")}
 const status=step===0?"Online":step===1?"Offline edit":step===2?"Reconnected, conflict":"Merged"
 return <section className="wrap peak" aria-label="Try Rizzbase live">
  <div className="sec-head"><span className="kicker">TRY IT LIVE</span><h2>Proof, not <em>promises.</em></h2><p className="sec-sub">Three live demos. Everything runs in your browser. Nothing is uploaded.</p></div>
  <div className="peak-card">
   <div className="peak-tabs" role="tablist" aria-label="Live demos">
    {TABS.map(([id,label],i)=><button key={id} ref={el=>{tabRefs.current[i]=el}} role="tab" id={"peak-tab-"+id} aria-controls={"peak-panel-"+id} aria-selected={tab===id} tabIndex={tab===id?0:-1} className={tab===id?"on":""} onClick={()=>setTab(id)} onKeyDown={e=>onTabKey(e,i)}>{label}</button>)}
   </div>
   {tab==="play"&&<div className="peak-grid" role="tabpanel" id="peak-panel-play" aria-labelledby="peak-tab-play"><div>
     <h3>Create a real encrypted project</h3><p>Add records, query them, then download a real V1 <code>.rizz</code> file encrypted with AES 256 GCM and PBKDF2 at 600000 rounds. Same format the SDKs read. Reloading starts fresh; nothing is stored.</p>
     <form className="peak-row" onSubmit={addRecord}><input aria-label="Record key" placeholder="key" value={k} maxLength={128} onChange={e=>setK(e.target.value)}/><input aria-label="Record value" placeholder="value" value={v} maxLength={2000} onChange={e=>setV(e.target.value)}/><button type="submit" className="peak-btn">Add record</button></form>
     <input aria-label="Query records" placeholder="Query records" value={q} onChange={e=>setQ(e.target.value)}/>
     <p className="peak-note">{shown.length} of {records.length} records shown.</p>
     {shown.length?<ul className="peak-list">{shown.map(r=><li key={r.id}><code>{r.key}</code><span>{r.value}</span><button type="button" className="peak-del" aria-label={"Delete record "+r.key} onClick={()=>{setRecords(records.filter(x=>x.id!==r.id));say("Record "+r.key+" deleted.")}}>Delete</button></li>)}</ul>:<p>No records match. Clear the query or add a record.</p>}
    </div><div>
     <label htmlFor="peak-pass">Passphrase</label>
     <input id="peak-pass" type="password" autoComplete="new-password" value={pass} onChange={e=>setPass(e.target.value)} placeholder="At least 8 characters, never leaves this tab"/>
     <button className="peak-btn dark" disabled={!!busy} onClick={download}>{busy||"Download playground.rizz"}</button>
     {msg&&<p className={err?"peak-msg peak-err":"peak-msg"} role="status" aria-live="polite">{msg}</p>}
    </div></div>}
   {tab==="doctor"&&<div className="peak-grid" role="tabpanel" id="peak-panel-doctor" aria-labelledby="peak-tab-doctor"><div>
     <h3>Doctor in your browser</h3><p>Drop a V1 <code>.rizz</code> file. It is read locally, never uploaded. With the passphrase, Doctor verifies authentication and contents. V2 projects are directories and are reported as unsupported here.</p>
     <div className={drag?"peak-drop drag":"peak-drop"} role="button" tabIndex={0} aria-label="Choose a .rizz file to verify"
       onDragOver={e=>{e.preventDefault();setDrag(true)}} onDragLeave={()=>setDrag(false)}
       onDrop={e=>{e.preventDefault();setDrag(false);pickFiles(e.dataTransfer.files)}}
       onClick={()=>fileRef.current?.click()}
       onKeyDown={e=>{if(e.key==="Enter"||e.key===" "){e.preventDefault();fileRef.current?.click()}}}>
       Drop .rizz file here or tap to choose{docFile&&<strong>{docFile.name}</strong>}</div>
     <input ref={fileRef} type="file" accept=".rizz" hidden aria-label="Choose a .rizz file" onChange={e=>{pickFiles(e.target.files);e.target.value=""}}/>
     <label htmlFor="peak-doc-pass">Passphrase</label>
     <input id="peak-doc-pass" type="password" autoComplete="current-password" value={docPass} onChange={e=>setDocPass(e.target.value)} placeholder="Stays in this tab"/>
     <button className="peak-btn dark" disabled={!docFile||docBusy} onClick={()=>docFile&&runDoctor(docFile)}>{docBusy?"Verifying":"Verify file"}</button>
     <p className="peak-note">Tip: try the playground download. You can enter the passphrase before or after choosing the file.</p>
    </div><div><h3>Integrity report</h3><div aria-live="polite">{report.length?<ul className="peak-list report">{report.map((l,i)=><li key={i}>{l}</li>)}</ul>:<p>No file checked yet.</p>}</div></div></div>}
   {tab==="sync"&&<div role="tabpanel" id="peak-panel-sync" aria-labelledby="peak-tab-sync">
     <h3>Offline edits, honest conflict</h3><p>Laptop and phone start in sync, edit the same record offline, then reconnect. Neither edit is silently lost. One becomes the live value, the other is kept as a conflict copy for manual merge.</p>
     <div className="peak-devices">
      <div className="peak-device"><strong>Laptop</strong><span>{status}</span><input aria-label="Laptop value" value={laptop} maxLength={120} onChange={e=>setLaptop(e.target.value)} disabled={step!==1}/></div>
      <div className="peak-device"><strong>Phone</strong><span>{status}</span><input aria-label="Phone value" value={phone} maxLength={120} onChange={e=>setPhone(e.target.value)} disabled={step!==1}/></div>
     </div>
     {step===0&&<button className="peak-btn dark" onClick={goOffline}>Go offline and edit both</button>}
     {step===1&&<div className="peak-row"><button className="peak-btn dark" onClick={reconnect}>Reconnect both devices</button><button className="peak-btn" onClick={resetSync}>Reset simulator</button></div>}
     {step===2&&<div className="peak-conflict"><strong>Conflict copy kept.</strong><p>Live value: {laptop}. Conflict copy: {phone}. Nothing was overwritten silently.</p><div className="peak-row"><button className="peak-btn" onClick={()=>keep(laptop)}>Keep laptop value</button><button className="peak-btn" onClick={()=>keep(phone)}>Keep phone value</button><button className="peak-btn" onClick={resetSync}>Reset simulator</button></div></div>}
     {step===3&&<div className="peak-conflict"><strong>Merged.</strong><p>Final value on both devices: {kept}</p><button className="peak-btn" onClick={resetSync}>Reset simulator</button></div>}
     {syncMsg&&<p className="peak-msg" role="status" aria-live="polite">{syncMsg}</p>}
   </div>}
  </div>
 </section>
}
