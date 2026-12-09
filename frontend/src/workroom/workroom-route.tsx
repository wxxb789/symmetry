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
  // Keyed <Show> below remounts this component per workroom id.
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
    history: async (fromSeq, toSeq) => {
      const query = new URLSearchParams({ after_seq: String(fromSeq - 1), to_seq: String(toSeq) });
      const page = await requestJson(EventsPage, `/api/v2/workrooms/${encodeURIComponent(id)}/events?${query.toString()}`);
      return page.ok ? page.data.events : [];
    },
  };
  return <WorkroomPage source={source} meta={{ repo: "symmetry", reference: id.slice(0, 8), title: "Workroom" }} userId={user.user_id} />;
}

export default function WorkroomRoute(): JSX.Element {
  const params = useParams();
  return (
    <Show when={params["id"]} keyed>
      {(id) => <LiveWorkroom id={id} />}
    </Show>
  );
}
