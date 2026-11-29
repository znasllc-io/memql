import { ContentSkeleton } from "../../../kit/ContentSkeleton";
import { useEffect, useMemo, useRef, useState } from "react";
import { AutoRefresh, Button, Caption, Head, Notice, Subhead, RecordList, RecordRow } from "../../../kit";
import { layout } from "./layout";
import { useAutomationGraph } from "./useAutomationGraph";
import { AutomationMap } from "./AutomationMap";
import { AutomationDetail } from "./AutomationDetail";
import { LoopStops } from "./LoopStops";
import { ReviewPollingDetail } from "./ReviewPolling";
import "./automations.css";
export function AutomationsSection() {
  const {graph,stops,reread}=useAutomationGraph();
  const [selected,select]=useState("");
  const root=useRef<HTMLDivElement>(null);
  const map=useMemo(()=>layout(graph.value ?? []),[graph.value]);
  const row=graph.value?.find(a=>a.name===selected);
  // A separately staged older bundle still calls the direct dispatcher. Only
  // advertise controls when the loaded automation actually calls the gate.
  const polling = row?.opaque.includes("builtin reviewsPollDueRequests") === true;
  useEffect(() => {
    if (row && root.current && root.current.clientWidth < 720) {
      root.current.querySelector<HTMLElement>(".os-automation-detail")?.focus();
    }
  }, [row?.name]);
  const clear=()=>{select("");requestAnimationFrame(()=>root.current?.querySelector<HTMLElement>('[aria-pressed="true"], [tabindex="0"]')?.focus());};
  return <div ref={root} className={`os-automations ${row?"has-selection":""} ${polling?"has-review-polling":""}`} onKeyDown={e=>{if(e.key==="Escape"){e.stopPropagation();clear();}}}>
    <Head title="Automations" meta={graph.state === "read" && !graph.error ? graph.value?.length : undefined}><AutoRefresh busy={graph.state==="reading"||stops.state==="reading"} onRefresh={reread} /></Head>
    {row?<div className="os-automation-back"><Button tone="quiet" onClick={clear}>Back to automations</Button></div>:null}
    <div className="os-automation-body"><div className="os-automation-overview">
      {graph.state==="failed"?<Notice tone="error" sentence="The cluster did not answer the automation graph." detail={graph.error}/>:graph.value===null?graph.state==="unread"?<Caption>Not connected to the cluster.</Caption>:<ContentSkeleton kind="map" label="Loading automation graph" />:graph.value.length===0?<Caption>This cluster loaded no automations.</Caption>:<>{map.cards.length?<AutomationMap map={map} selected={row?.name ?? ""} select={select}/>:null}{map.standalone.length?<section className="os-automation-alone"><Subhead meta={map.standalone.length}>Stand alone</Subhead><Caption>Nothing these write starts another automation, and nothing another automation writes starts them.</Caption><RecordList as="ul" label="Standalone automations">{map.standalone.map(a=><RecordRow key={a.name} name={a.name} open={row?.name===a.name} onOpen={()=>select(a.name)} />)}</RecordList></section>:null}</>}
      <LoopStops reading={stops}/>
    </div><aside tabIndex={-1} className="os-automation-detail" aria-label="Automation details">{polling ? <ReviewPollingDetail><AutomationDetail row={row} rows={graph.value ?? []} select={select}/></ReviewPollingDetail> : <AutomationDetail row={row} rows={graph.value ?? []} select={select}/>}</aside></div>
  </div>;
}
