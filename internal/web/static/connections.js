(() => {
  'use strict';
  let callback;
  if(location.pathname==='/connections/collections/callback'){
    const fragment=location.hash.slice(1);
    history.replaceState(history.state,'',location.pathname);
    const p=new URLSearchParams(fragment);
    if(fragment.length<=1024&&[...p.keys()].length===2&&p.getAll('state').length===1&&p.getAll('code').length===1)callback={state:p.get('state'),code:p.get('code')};
  }
  window.initWatchtowerConnections=(app,m,send,navigate,error)=>{
    const messages=JSON.parse(app.dataset.messages),t=s=>messages[s]||s;
    if(app.dataset.screen==='connection-callback'){
      const status=app.querySelector('#connection-callback-status');
      if(!callback){status.textContent=t('This handoff is missing or expired. Start again from the saved monitor in Watchtower.');return;}
      const data=callback;callback=undefined;
      send('/connections/collections/complete','POST',data,result=>{status.textContent=t('Connection saved.');navigate(result.destination);});
      return;
    }
    const dirty=()=>app.dataset.dirty==='yes';
    const base='/monitors/'+m.ID;
    app.querySelector('[data-connect]')?.addEventListener('click',()=>{
      if(dirty())return error(t('Save the draft before using the saved monitor.'));
      const trigger=app.querySelector('#delivery-trigger').value;
      send(base+'/connections','POST',{revision:m.Revision,trigger},result=>{
        const destination=new URL(result.destination);
        if(destination.origin!==app.dataset.collectionsOrigin||destination.pathname!=='/connections/new'||destination.search)return error(t('The connection changed or expired. Reload and start again.'));
        location.assign(destination.href);
      });
    });
    app.querySelectorAll('[data-connection-action]').forEach(button=>button.onclick=()=>{
      if(dirty())return error(t('Save the draft before using the saved monitor.'));
      const op=button.dataset.connectionAction;
      const prompts={disconnect:t('Disconnect and discard pending deliveries? Saved records remain in Collections.'),forget:t('Confirm that you revoked the connection in Collections. Local removal permanently discards its credential and pending deliveries.'),reconnect:t('Suspend delivery and review a replacement connection? Old queued events will not be rerouted.')};
      if(prompts[op]&&!confirm(prompts[op]))return;
      send(base+'/connections/'+op,'POST',{revision:m.Revision,confirm:!!prompts[op]},()=>navigate(location.href));
    });
    app.querySelectorAll('[data-retry-delivery]').forEach(button=>button.onclick=()=>send(base+'/runs/'+button.dataset.retryDelivery+'/retry-delivery','POST',{revision:m.Revision},()=>navigate(location.href)));
  };
})();
