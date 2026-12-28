import {el, setText} from './core.js';

const names = {
  model:['model','modelid'],
  reasoning:['reasoningeffort','reasoning','thinkinglevel','thinking'],
  permissions:['permissions','permissionpolicy','approvalpolicy'],
};
const normalize = value => String(value || '').toLowerCase().replace(/[-_.\s]/g,'');
const primitive = value => value === null || ['string','number','boolean'].includes(typeof value);
const encoded = value => JSON.stringify(value);
const display = value => typeof value === 'string' ? value : encoded(value);

// Only use schema-advertised values, labels and mutability, never invented
// model names/reasoning levels or a chat override for a session-wide change.
export function sessionChoice(config, kind) {
  const properties = config?.schema?.properties || {};
  let key = names[kind].map(name => Object.keys(properties).find(key => normalize(key) === name)).find(Boolean);
  if (!key) key = Object.keys(properties).find(key => names[kind].includes(normalize(properties[key]?.title)));
  if (!key) return null;
  const schema = properties[key];
  if (!schema || typeof schema !== 'object') return null;
  const choices = (Array.isArray(schema.enum) ? schema.enum : []).flatMap((value,index) => primitive(value) ? [{value,label:schema.enumLabels?.[index] || display(value)}] : []);
  const current = config.values && Object.hasOwn(config.values,key) ? config.values[key] : schema.default;
  const selected = choices.find(option => encoded(option.value) === encoded(current));
  return {key,current,label:selected?.label ?? (current === undefined ? 'Unavailable' : display(current)),choices,
    mutable:schema.readOnly !== true && schema.sessionMutable === true && choices.length > 0};
}

// The bridge's live state is not a session.config property. Its model catalogue
// comes from root.agents[].models, and reasoning belongs to model.configSchema.
export function pickerChoice(state, kind) {
  if(kind==='permissions'){
    const policy=state.modelState?.permissions;
    if(!policy)return sessionChoice(state.config,kind);
    const advertised=sessionChoice({schema:{properties:{permissions:policy.schema}},values:{permissions:policy.value}},kind);
    if(!advertised)return null;
    return {...advertised,inference:true,mutable:state.modelState.canConfigure===true && policy.schema.readOnly!==true && advertised.choices.length>0,inspectable:advertised.choices.length>0};
  }
  const live = state.modelState, legacy = live?.canSelectPerTurn ? null : sessionChoice(state.config,kind);
  if (!live) return legacy;
  if(live.canSelectPerTurn===true && kind==='reasoning' && !Object.hasOwn(live,'reasoning'))return null;
  if(live.canSelectPerTurn===true && kind==='model'){
    const choices=[{value:'',label:'Use session / CLI default'},...(live.models || []).map(m=>({value:m.id,label:m.name || m.id}))];
    const current=state.draftModel || '',selected=choices.find(o=>o.value===current);
    return {key:'turn-model',current,label:current?(selected?.label || current):(live.model?.name || live.model?.id || 'Agent default'),choices,perTurn:true,mutable:choices.length>1};
  }
  const management = live.canConfigure === true;
  if (kind === 'model' && live.model?.id) {
    const choices = (live.models || []).map(model => ({value:model.id,label:model.name || model.id}));
    return {...legacy,key:legacy?.key || 'model',current:live.model.id,label:live.model.name || live.model.id,
      choices:!management && legacy?.mutable ? legacy.choices : choices,inference:management,
      mutable:management ? choices.length > 0 : legacy?.mutable === true,inspectable:choices.length > 0};
  }
  if (kind === 'reasoning' && Object.hasOwn(live,'reasoning')) {
    const model = live.model, schema = model?.configSchema || live.models?.find(item => item.id === model?.id)?.configSchema;
    const advertised = sessionChoice({schema,values:{reasoning:live.reasoning}},'reasoning');
    const choices = !management && legacy?.mutable ? legacy.choices : advertised?.choices || [];
    // zot reports an empty running level when reasoning is off. Keep the wire
    // value intact; an advertised off label supplies its human-readable form.
    const current = live.reasoning === '' && choices.some(option => option.value === 'off') ? 'off' : live.reasoning;
    const selected = choices.find(option => option.value === current);
    return {...legacy,key:legacy?.key || advertised?.key || 'reasoning',current,
      label:selected?.label ?? (current === '' ? 'Off' : display(current)),choices,
      inference:management,mutable:management ? choices.length > 0 : legacy?.mutable === true,inspectable:choices.length > 0};
  }
  return legacy;
}

export function createSessionPickers({modelButton, reasoningButton, permissionsButton, getState, openDialog, fields, command, setDraftModel}) {
  const buttons = {model:modelButton,reasoning:reasoningButton,...(permissionsButton ? {permissions:permissionsButton} : {})};
  const labels = {};
  for (const [kind,button] of Object.entries(buttons)) {
    const icon = el('span',kind === 'model' ? '◈' : kind==='permissions' ? '⚿' : '◇'); icon.setAttribute('aria-hidden','true');
    labels[kind] = el('span'); button.append(icon,labels[kind]);
    button.onclick = () => {
      const captured = {...getState()}, choice = pickerChoice(captured,kind);
      if (!captured.ready || !choice || !choice.mutable && !choice.inspectable) return;
      const title = kind === 'model' ? 'Model' : kind==='permissions' ? 'Permissions' : 'Reasoning';
      openDialog(`Change ${title.toLowerCase()}`, () => {
        const label = el('label',title), select = el('select'); select.setAttribute('aria-label',title);
        for (const option of choice.choices) {
          const node = el('option',option.label); node.value = encoded(option.value); select.append(node);
        }
        // A current value outside the advertised enum remains visible, but is
        // not an offered replacement value and cannot accidentally be applied.
        if (!choice.choices.some(option => encoded(option.value) === encoded(choice.current))) {
          const current = el('option',`${choice.label} (current)`); current.value=''; current.disabled=true; select.append(current); select.value='';
        } else select.value=encoded(choice.current);
        label.append(select); fields.append(label);
        if(choice.perTurn)fields.append(el('p','This model applies when you submit the next message or queued follow-up. Choosing it here is local and sends no prompt or host configuration change.'));
        if(kind==='reasoning' && captured.modelState?.canSelectPerTurn && choice.inference)fields.append(el('p','Applies immediately to the idle session without sending a prompt. Options reflect the current session model; selecting another model for your next message may change them.'));
        if(kind==='permissions'){
          fields.append(el('p','Session-wide policy, not a turn option. In Copilot, Allow All (YOLO) skips individual tool, path and URL approvals; Assisted uses agent review and is not a security boundary. Other agents define their own policies. Host restrictions still apply. No prompt is sent.'));
          const warning=el('label','I understand this changes approvals for the whole session.');
          const acknowledgement=el('input');acknowledgement.type='checkbox';warning.append(acknowledgement);fields.append(warning);
          select.permissionAcknowledgement=acknowledgement;
        }
        if (!choice.mutable) fields.append(el('p','This host publishes choices but does not advertise a session-setting change for them. Apply is unavailable; no prompt or model turn will be sent.'));
        return select;
      }, async select => {
        const now = getState(), latest = pickerChoice(now,kind);
        if (!now.ready || now.scope !== captured.scope || now.generation !== captured.generation || !latest?.mutable || latest.key !== choice.key || encoded(latest.current) !== encoded(choice.current)) {
          throw new Error('Session configuration changed. Cancel and reopen this selector.');
        }
        const option = latest.choices.find(option => encoded(option.value) === select.value);
        if (!option) throw new Error('Choose an advertised option.');
        if (encoded(option.value) === encoded(latest.current)) return;
        if(kind==='permissions' && !select.permissionAcknowledgement.checked)throw new Error('Confirm the session-wide permission change.');
        if(latest.perTurn){if(!setDraftModel)throw new Error('Per-turn selection is unavailable.');setDraftModel(option.value);return;}
        const patch = latest.inference ? {inference:{[kind]:option.value}} : {config:{[latest.key]:option.value}};
        await command(captured.path,'PATCH',patch);
        // Button labels change only when AHP confirms the session projection.
      }, {cancel:'Cancel',apply:'Apply',...(!choice.mutable ? {applyDisabled:true} : {})});
    };
  }
  return {
    render() {
      const state = getState();
      for (const [kind,button] of Object.entries(buttons)) {
        const choice = pickerChoice(state,kind), name = kind === 'model' ? 'Model' : kind==='permissions' ? 'Permissions' : 'Reasoning';
        setText(labels[kind],kind==='permissions' && choice ? `Permissions: ${choice.label}` : choice?.label ?? `${name} unavailable`);
        button.disabled = !state.ready || !choice || !choice.mutable && !choice.inspectable;
        button.title = `${name}: ${choice?.label ?? 'unavailable'}${choice?.perTurn ? ' (next message / queued follow-up)' : choice && !choice.mutable ? ' (read-only; no session change advertised)' : ''}`;
        button.setAttribute('aria-label',button.title);
      }
    },
  };
}
