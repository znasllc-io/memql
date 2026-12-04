import { expect, it, vi } from "vitest";
import { fetchScene, type Request } from "../src/data";
import { compose, contentOf, type Scene } from "../src/scene";
import { generationContext } from "../src/visualFeedback";

it.each(["Settings", "Apps"])("opens the first %s design on Fleet and reuses its independent default the next day", async view => {
  const model = contentOf([{name:"Private account label"}], {});
  const seed = compose(model, [])!;
  const generated: Scene = {...seed, layout:{rowDensity:"compact"}};
  let stored: Scene | undefined;
  const call = vi.fn(async (path: string, method = "GET", body?: unknown) => {
    if (method === "GET") return {default:stored, scene:stored, liked:[], rejected:[]};
    if (path.endsWith("/initialize") && method==="POST") {
      expect(body).toMatchObject({provider:"kimi-code",workGoalId:"day-one",context:{view}});
      expect(JSON.stringify(body)).not.toContain("Private account label");
      stored=generated;
      return {default:generated,scene:generated,liked:[],rejected:[]};
    }
    throw Error("unexpected " + method + " " + path);
  });
  const context = generationContext(model,true,{viewLabel:view,deck:true});
  const opening = vi.fn();
  const load = (day: string) => fetchScene(call as Request,view,{},model,new AbortController().signal,undefined,
    {workGoalId:day, context,generating:opening});
  const first = await load("day-one");
  expect(first.spec).toEqual(generated);
  expect(first.liked).toEqual([]);
  expect(first.starred).toEqual(generated);
  expect(await load("day-two")).toEqual(first);
  expect(opening).toHaveBeenCalledTimes(1);
  expect(call.mock.calls.filter(([,method])=>method==="POST")).toHaveLength(1);
  expect(call.mock.calls[2]?.[0]).toContain("workGoalId=day-two");
});

it("reports a cold-load failure without registering the local preview as a default", async () => {
  const model=contentOf([{name:"A"}],{});
  const request=vi.fn(async (_path:string, method="GET")=>{
    if(method==="GET")return {scene:null,default:null,liked:[],rejected:[]};
    throw Error("Fleet unavailable");
  });
  await expect(fetchScene(request as Request,"Settings",{},model,new AbortController().signal,undefined,
    {workGoalId:"day-one",context:generationContext(model,true,{viewLabel:"Settings"}),generating:vi.fn()}))
    .rejects.toThrow("Fleet unavailable");
  expect(request.mock.calls.map(([,method])=>method)).toEqual(["GET","POST"]);
});
