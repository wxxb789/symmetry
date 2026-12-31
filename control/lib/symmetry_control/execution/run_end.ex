defmodule SymmetryControl.Execution.RunEnd do
  @moduledoc """
  How a Run stops: the only writer of the `stopping` and terminal Run states.

  Both functions run inside the caller's transaction. Authority to end a Run is judged by
  `SymmetryControl.Execution.Fence`, not here: `end!/2` takes a chain locked through it,
  while `request_stop!/3` needs only the room lock and guards the Run state in its own
  update.

  `end!/2` commits one End: the canonical terminal transition, the owning Execution
  Request projection, open turn receipts, pending approvals and collected session
  outcomes. It never records a stop fact and never releases writer occupancy. It does
  not bump `state_version`; it returns the rooms the caller must bump, so a batch can
  bump each room once.

  | Cause | Run state | Execution Request | Turn receipts close as |
  | --- | --- | --- | --- |
  | `{:settle, transition_id, body}` | the daemon's `body["state"]` | from the Run state | `terminal` |
  | `:expire` | `failed` | `held_for_human` | `expired` |
  | `{:switch, switch_id}` | `stopped` | `done` | `switched` |
  | `:forfeit` | `forfeited` | `held_for_human`, only while open | `forfeited` |

  A `succeeded` or `stopped` Run settles its Request to `done`, any other terminal to
  `held_for_human`; nothing is requeued (ADR 0005 D3). Only the Run of the Request's
  current generation moves it, and a `superseded` Request never moves.

  A committed terminal is never overwritten. On an already ended Run, `{:switch, _}` only
  repairs a lagging Request projection and `:forfeit` also closes leftover receipts and
  approvals; the other causes reject such a Run before reaching this module.

  `never_started?/1` reads the same lifecycle back: which terminals prove that a Run's
  process tree was never launched.
  """

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.TurnReceipts

  @stoppable_states ["claimed", "running"]
  @active_request_states ["pending", "running", "applied"]

  @type cause :: {:settle, String.t(), map()} | :expire | {:switch, String.t()} | :forfeit

  @typedoc """
  `run`, `request` and `room` are the locked rows advanced past this call's writes.
  `rooms` lists the room ids whose `state_version` must be bumped.
  """
  @type result :: %{
          ended?: boolean(),
          run: map(),
          request: map(),
          room: map(),
          approval_events: [map()],
          rooms: [String.t()]
        }

  @doc """
  Ends the Run of a locked chain that holds `run`, `request` and `room`.

  A first settlement or expiry also needs `session_ids`, locked by the Fence profile.
  """
  @spec end!(Fence.t(), cause()) :: result()
  def end!(%Fence{run: %{terminal_transition_id: nil}} = chain, cause) do
    {transition_id, body} = terminal(chain.run, cause)
    run = write_terminal!(chain.run, transition_id, body)
    request = project_request!(chain.request, run, run.state, cause)
    TurnReceipts.close_open_for_run!(run.id, closed_reason(cause))
    {room, approval_events} = expire_approvals!(chain.room, run.id)
    propagate_session_outcome!(chain.session_ids, run.state)

    %{ended?: true, run: run, request: request, room: room, approval_events: approval_events, rooms: [room.id]}
  end

  def end!(%Fence{run: run, request: request, room: room}, {:switch, _switch_id} = cause) do
    projected = project_request!(request, run, run.state, cause)
    rooms = if projected == request, do: [], else: [room.id]

    %{ended?: false, run: run, request: projected, room: room, approval_events: [], rooms: rooms}
  end

  def end!(%Fence{run: run, request: request, room: room}, :forfeit) do
    TurnReceipts.close_open_for_run!(run.id, closed_reason(:forfeit))
    {advanced, approval_events} = expire_approvals!(room, run.id)
    projected = project_request!(request, run, "forfeited", :forfeit)
    rooms = if approval_events == [] and projected == request, do: [], else: [room.id]

    %{ended?: false, run: run, request: projected, room: advanced, approval_events: approval_events, rooms: rooms}
  end

  @doc """
  Asks a non-ended Run to stop (Pause & Take Over, Agent Switch).

  Moves a `claimed` or `running` Run to `stopping` (a `stopping` Run stays as it is),
  queues one `abort` command and expires its pending approvals. `room` must carry the
  current `room_seq`; the returned room is advanced past the expiry events.
  """
  @spec request_stop!(String.t(), map(), map()) :: %{command: map(), approval_events: [map()], room: map()}
  def request_stop!(run_id, room, abort_payload) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^UUID.cast!(run_id), :binary_id) and r.state in @stoppable_states),
      set: [state: "stopping", updated_at: Clock.now()]
    )

    command = Command.insert_run_command!(run_id, "abort", payload: abort_payload)
    {room, approval_events} = expire_approvals!(room, run_id)

    %{command: command, approval_events: approval_events, room: room}
  end

  @doc """
  Reports whether Control has verified that this admitted writer attempt never
  launched its OS process tree. A deterministic prelaunch End proves the daemon
  settled before launch; an expired Run with no turn evidence proves no Start
  or turn was ever recorded before Control ended it. Claimed or failed Runs
  without one of these terminal facts are unproven (GDD writers do not use
  StartTurn, so absence of turn rows alone is insufficient).
  """
  @spec never_started?(map()) :: boolean()
  def never_started?(%{state: "failed"} = run) do
    cond do
      run.terminal_transition_id == prelaunch_transition_id(run) ->
        is_nil(run.last_turn_id)

      run.terminal_transition_id == expiry_transition_id(run) ->
        is_nil(run.subject_commit_oid) and is_nil(run.active_turn_id) and is_nil(run.last_turn_id) and
          not Repo.exists?(from(i in "gdd_stage_intents", where: i.admitted_run_id == type(^run.id, :binary_id))) and
          not Repo.exists?(from(t in "turn_receipts", where: t.run_id == type(^run.id, :binary_id)))

      true ->
        false
    end
  end

  def never_started?(_run), do: false

  # The daemon mints this End for a Run it settles before launch.
  defp prelaunch_transition_id(run) do
    "prelaunch-" <> (:sha256 |> :crypto.hash(run.id) |> Base.encode16(case: :lower) |> binary_part(0, 32))
  end

  defp expiry_transition_id(run), do: "expire-" <> run.id

  defp terminal(_run, {:settle, transition_id, body}), do: {transition_id, body}
  defp terminal(run, :expire), do: canonical_terminal(run, expiry_transition_id(run), "failed")
  defp terminal(run, {:switch, switch_id}), do: canonical_terminal(run, "switch-stop-" <> switch_id, "stopped")
  defp terminal(run, :forfeit), do: canonical_terminal(run, "forfeit-" <> run.id, "forfeited")

  # The stored canonical TerminalTransition lets the terminal endpoint replay a
  # Control-authored End exactly, including past grace with an instance token.
  defp canonical_terminal(run, transition_id, state) do
    {transition_id,
     %{
       "schema_version" => "symmetry.v2.terminal_transition",
       "claim_id" => run.claim_id,
       "transition_id" => transition_id,
       "state" => state
     }}
  end

  defp write_terminal!(run, transition_id, body) do
    digest = CanonicalJson.sha256(body)
    now = Clock.now()

    {1, _rows} =
      Repo.update_all(
        from(r in "runs",
          where:
            r.id == type(^run.id, :binary_id) and is_nil(r.terminal_transition_id) and
              r.claim_id == type(^run.claim_id, :binary_id) and r.generation == ^run.generation
        ),
        set: [
          state: body["state"],
          terminal_transition_id: transition_id,
          terminal_body_sha256: digest,
          terminal_body: body,
          terminal_accepted_at: now,
          active_turn_id: nil,
          active_turn_steer_mode: nil,
          updated_at: now
        ]
      )

    %{
      run
      | state: body["state"],
        terminal_transition_id: transition_id,
        terminal_body_sha256: digest,
        terminal_body: body,
        terminal_accepted_at: now,
        active_turn_id: nil,
        active_turn_steer_mode: nil
    }
  end

  # A Run of a superseded generation never moves its Request.
  defp project_request!(request, run, run_state, cause) do
    target = request_state(run_state)

    if request.current_generation == run.generation and projectable?(request.state, cause) and
         request.state != target do
      Repo.update_all(
        from(e in "execution_requests", where: e.id == type(^request.id, :binary_id)),
        set: [state: target, updated_at: Clock.now()]
      )

      %{request | state: target}
    else
      request
    end
  end

  # Forfeiture covers every Run of an instance, ended ones included, so it only holds
  # Requests that are still open.
  defp projectable?(state, :forfeit), do: state in @active_request_states
  defp projectable?(state, _cause), do: state != "superseded"

  defp request_state("succeeded"), do: "done"
  defp request_state("stopped"), do: "done"
  defp request_state(_failed_or_forfeited), do: "held_for_human"

  defp closed_reason({:settle, _transition_id, _body}), do: "terminal"
  defp closed_reason(:expire), do: "expired"
  defp closed_reason({:switch, _switch_id}), do: "switched"
  defp closed_reason(:forfeit), do: "forfeited"

  defp expire_approvals!(room, run_id) do
    case Approvals.expire_for_run!(room, run_id) do
      [] -> {room, []}
      events -> {%{room | room_seq: List.last(events)["seq"]}, events}
    end
  end

  defp propagate_session_outcome!([_ | _] = session_uuids, state) when state in ["succeeded", "failed"] do
    Repo.query!(
      """
      UPDATE collected_sessions
      SET outcome = $2
      WHERE id = ANY($1::uuid[])
      """,
      [session_uuids, state]
    )
  end

  defp propagate_session_outcome!(_session_uuids, _state), do: :ok
end
