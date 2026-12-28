import {el, setText} from './core.js';

export function validateAgentSelection(catalog,provider,dirs) {
  const agent=catalog?.agents?.find(a=>a.provider===provider);
  if(!agent)throw new Error('Choose an agent advertised by this host.');
  if(dirs.length>1 && !agent.multipleWorkingDirectories)throw new Error('This agent supports only one working directory.');
  return agent;
}

// The clicked host is captured for discovery, resolution and submission. Changing
// sidebar selection cannot redirect this dialog or its asynchronous responses.
export function buildSessionCreation({fields,field,jsonObject,path,hostID,getHost,request,command,onError}) {
  const target=el('p',`Host: ${getHost()?.label || hostID}`);fields.append(target);
  const current=()=>target.parentNode===fields;
  const title=field('Title'),agentLabel=el('label','Agent'),provider=el('select');provider.setAttribute('aria-label','Agent');provider.disabled=true;agentLabel.append(provider);fields.append(agentLabel);
  const dirs=field('Remote working directories, one absolute path or URI per line','','textarea'),hint=el('p','Loading available host agents…');fields.append(hint);
  const config=field('Configuration values (JSON object)','{}','textarea'),resolve=el('button','Resolve provider configuration'),result=el('pre');resolve.type='button';resolve.disabled=true;fields.append(resolve,result);
  let catalog=null,sequence=0;
  const directories=()=>dirs.value.split('\n').map(s=>s.trim()).filter(Boolean);
  function update(){
    const agent=catalog?.agents.find(a=>a.provider===provider.value);
    resolve.disabled=!agent;config.disabled=agent?.provider==='copilot';
    hint.textContent=agent?`${agent.description || agent.name || agent.provider} — ${agent.multipleWorkingDirectories?'multiple working directories supported':'one working directory per session'}. ${agent.provider==='copilot'?'Copilot uses CLI credentials and startup configuration on the host; no extra client login.':'Omit directories to use this agent’s host default.'}`:'Choose which agent should own this session.';
    if(config.disabled)config.value='{}';
  }
  provider.onchange=()=>{sequence++;config.value='{}';result.textContent='';update();};
  async function discover(){
    const received=await request(`${path}/agents`);
    if(!received || received.hostId!==hostID || !Array.isArray(received.agents))throw new Error('Invalid host agent catalogue.');
    return received;
  }
  const loaded=discover().then(received=>{
    if(!current())return;catalog=received;provider.replaceChildren();
    if(catalog.agents.length!==1){const placeholder=el('option','Choose an agent…');placeholder.value='';provider.append(placeholder);}
    for(const agent of catalog.agents){const option=el('option',`${agent.name || agent.provider} (${agent.provider})`);option.value=agent.provider;provider.append(option);}
    provider.value=catalog.agents.length===1?catalog.agents[0].provider:'';provider.disabled=!catalog.agents.length;update();
    if(!catalog.agents.length)hint.textContent='This host advertises no available agents.';
  }).catch(error=>{if(current())hint.textContent=error.message;onError?.(error);});
  resolve.onclick=async()=>{
    const seq=++sequence;
    try {
      const agent=validateAgentSelection(catalog,provider.value,directories());
      const body={provider:agent.provider,config:config.disabled?{}:jsonObject(config)};const first=directories()[0];if(first)body.workingDirectory=first;
      const resolved=await request(`${path}/session-config/resolve`,'POST',body);
      if(!current() || seq!==sequence)return;
      setText(result,JSON.stringify(resolved,null,2));
      if(resolved?.schema?.properties && Object.keys(resolved.schema.properties).length===0){config.value='{}';config.disabled=true;}
    }catch(error){if(current() && seq===sequence)setText(result,error.message);onError?.(error);}
  };
  return {loaded,async submit(){
    await loaded;if(!current() || !catalog)throw new Error('Host agent discovery has not completed.');
    const requested=provider.value,workingDirectories=directories(),latest=await discover();
    if(!current())return false;
    if(latest.generation!==catalog.generation || getHost()?.status!=='connected')throw new Error('Host connection changed. Cancel and reopen this dialog.');
    validateAgentSelection(latest,requested,workingDirectories);
    if(provider.value!==requested)throw new Error('Agent selection changed. Submit again after reviewing it.');
    await command(`${path}/sessions`,'POST',{title:title.value,provider:requested,workingDirectories,config:config.disabled?{}:jsonObject(config)});
  }};
}
