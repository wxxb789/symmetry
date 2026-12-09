defmodule SymmetryControl.Workrooms do
  @moduledoc """
  Task Workrooms: the durable room stream, epoch-bounded targeting, physical writer
  claims, human relay driver CAS, live replay projections, and agent switch handoffs.

  All mutations commit event + command + wakeup state in one PostgreSQL transaction;
  broadcasts are hints only and never the source of truth.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Claims
  alias SymmetryControl.Workrooms.Commands
  alias SymmetryControl.Workrooms.ContextBuilder
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControl.Workrooms.Switches

  defdelegate create(project_id, attrs \\ %{}), to: Messages
  defdelegate promote(workroom_id, credential, attrs \\ %{}), to: Messages
  defdelegate open_thread(workroom_id, credential, attrs), to: Messages
  defdelegate post_message(workroom_id, credential, attrs), to: Messages
  defdelegate publish_reply(workroom_id, run_id, credential, attrs), to: Messages
  defdelegate hold_stale_reply(workroom_id, run_id, credential, attrs), to: Messages
  defdelegate start_turn(run_id, credential, attrs), to: Steering
  defdelegate ack_steer_applied(run_id, command_id, credential, attrs), to: Steering, as: :ack_applied
  defdelegate resolve_unapplied_steer(run_id, command_id, credential, attrs), to: Steering, as: :resolve_unapplied
  defdelegate acquire_claim(worktree_id, credential, attrs), to: Claims, as: :acquire
  defdelegate release_claim(worktree_id, credential, attrs), to: Claims, as: :release
  defdelegate fetch_claim(instance_id, worktree_id), to: Claims
  defdelegate take_driver(task_id, credential, attrs), to: Driver
  defdelegate pause_take_over(task_id, credential, attrs), to: Driver
  defdelegate initiate_switch(task_id, credential, attrs), to: Switches, as: :initiate
  defdelegate complete_switch(switch_id, credential, body), to: Switches, as: :complete
  defdelegate redact(workroom_id, credential, seq, reason \\ nil), to: Redaction
  defdelegate request_approval(workroom_id, run_id, credential, attrs), to: Approvals, as: :request
  defdelegate resolve_approval(workroom_id, approval_id, credential, decision), to: Approvals, as: :resolve
  defdelegate join_payload(workroom_id, credential, after_seq, redaction_version), to: Query, as: :join
  defdelegate events(workroom_id, credential, opts), to: Query
  defdelegate pending_commands(workroom_id, credential), to: Commands, as: :pending
  defdelegate acknowledge_command(workroom_id, credential, attrs), to: Commands, as: :acknowledge
  defdelegate build_context(workroom, opts \\ []), to: ContextBuilder, as: :build
  defdelegate envelope(event, participants \\ %{}), to: ContextBuilder

  @spec room(String.t()) :: map() | nil
  def room(workroom_id) do
    case Support.cast_uuid(workroom_id) do
      {:ok, _uuid} ->
        try do
          Support.fetch_room!(workroom_id)
        rescue
          _error -> nil
        end

      :error ->
        nil
    end
  end

  @spec room_for_task(String.t()) :: map() | nil
  def room_for_task(task_id) do
    with {:ok, uuid} <- Support.cast_uuid(task_id),
         %{id: id} <-
           Repo.one(
             from(w in "workrooms",
               where: w.task_id == type(^uuid, :binary_id),
               select: %{id: w.id}
             )
           ) do
      Support.fetch_room!(Support.uuid_string(id))
    else
      _other -> nil
    end
  end
end
