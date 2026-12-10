import type { JSX } from "@solidjs/web";
import { useParams } from "@solidjs/router";
import { createSignal, onSettled, Show, untrack, useContext } from "solid-js";
import { requestJson } from "../lib/api.ts";
import { EventsPage } from "../lib/wire-schemas.ts";
import { connectWorkroom, type ConnectionState } from "../lib/workroom-socket.ts";
import { SessionContext } from "../shell/session.tsx";
import type { WorkroomSource } from "./source.ts";
import { WorkroomPage } from "./workroom-page.tsx";

function LiveWorkroom(props: { readonly id: string }): JSX.Element {
  const user = useContext(SessionContext);
  const id = untrack(() => props.id);
  const [state, setState] = createSignal<ConnectionState>("connecting");
  const connection = connectWorkroom(id);
  connection.onState((next) => setState(next));
  onSettled(() => () => connection.dispose());
  const source: WorkroomSource = {
    workroomId: id,
    channel: connection.channel,
    view: connection.view,
    state,
    send: connection.send,
    history: async (fromSeq, toSeq, signal) => {
      const limit = Math.min(500, Math.max(1, toSeq - fromSeq + 1));
      const query = new URLSearchParams({ after_seq: String(fromSeq - 1), to_seq: String(toSeq), limit: String(limit) });
      const page = await requestJson(EventsPage, `/api/v2/workrooms/${encodeURIComponent(id)}/events?${query.toString()}`, { signal });
      return page.ok ? page.data : null;
    },
  };
  return <WorkroomPage source={source} meta={{ repo: "symmetry", reference: id.slice(0, 8), title: "Workroom" }} userId={user.id} />;
}

export default function WorkroomRoute(): JSX.Element {
  const params = useParams();
  return (
    <Show when={params["id"]} keyed>
      {(id) => <LiveWorkroom id={id} />}
    </Show>
  );
}
