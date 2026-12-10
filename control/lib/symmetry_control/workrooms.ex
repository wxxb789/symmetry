defmodule SymmetryControl.Workrooms do
  @moduledoc """
  Task Workrooms: the durable room stream, epoch-bounded targeting, physical writer
  claims, human relay driver CAS, live replay projections, and agent switch handoffs.

  All mutations commit event + command + wakeup state in one PostgreSQL transaction;
  broadcasts are hints only and never the source of truth.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Claims
  alias SymmetryControl.Workrooms.Commands
  alias SymmetryControl.Workrooms.ContextBuilder
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Workrooms.Threads

  defdelegate create(project_id, attrs \\ %{}), to: Messages
  defdelegate promote(workroom_id, credential, attrs \\ %{}), to: Messages
  defdelegate open_thread(workroom_id, credential, attrs), to: Messages
  defdelegate subscribe_thread(workroom_id, thread_id, credential), to: Messages
  defdelegate summarize_thread(workroom_id, thread_id, credential, attrs), to: Messages
  defdelegate list_inbox(credential, opts \\ []), to: Threads
  defdelegate pin_artifact(task_id, credential, attrs), to: Threads
  defdelegate update_plan_item(workroom_id, credential, attrs), to: Threads
  defdelegate post_message(workroom_id, credential, attrs), to: Messages
  defdelegate post_system_message(workroom_id, attrs), to: Messages
  defdelegate publish_reply(workroom_id, run_id, credential, attrs), to: Messages
  defdelegate hold_stale_reply(workroom_id, run_id, credential, attrs), to: Messages
  defdelegate admit_next(workroom_id, credential, attrs \\ %{}), to: Admission
  defdelegate start_turn(run_id, credential, attrs), to: Steering
  defdelegate ack_steer_applied(run_id, command_id, credential, attrs), to: Steering, as: :ack_applied
  defdelegate resolve_unapplied_steer(run_id, command_id, credential, attrs), to: Steering, as: :resolve_unapplied
  defdelegate acquire_claim(worktree_id, credential, attrs), to: Claims, as: :acquire
  defdelegate release_claim(worktree_id, credential, attrs), to: Claims, as: :release
  defdelegate fetch_claim(instance_id, worktree_id), to: Claims
  defdelegate take_driver(task_id, credential, attrs), to: Driver
  defdelegate pause_take_over(task_id, credential, attrs), to: Driver
  defdelegate initiate_switch(task_id, credential, attrs), to: Switches, as: :initiate
  defdelegate get_switch_handoff(switch_id, credential), to: Switches, as: :get_handoff
  defdelegate complete_switch(switch_id, credential, body), to: Switches, as: :complete
  defdelegate record_switch_resumed(switch_id, credential, attrs), to: Switches, as: :record_resumed
  defdelegate stage_relay_candidate(task_id, credential, attrs), to: SnapshotRelay, as: :stage_candidate
  defdelegate get_relay_transfer(transfer_id, credential), to: SnapshotRelay, as: :get_transfer
  defdelegate consent_relay_transfer(transfer_id, credential, attrs), to: SnapshotRelay, as: :consent
  defdelegate reserve_relay_transfer(transfer_id, credential, attrs), to: SnapshotRelay, as: :reserve_transfer
  defdelegate reconcile_relay_transfer(transfer_id, credential, attrs \\ %{}), to: SnapshotRelay, as: :reconcile_transfer
  defdelegate complete_relay_transfer(transfer_id, credential, attrs), to: SnapshotRelay, as: :complete_transfer
  defdelegate report_diff_projection(task_id, credential, attrs), to: SnapshotRelay, as: :report_diff_projection
  defdelegate redact(workroom_id, credential, seq, reason \\ nil, client_command_id \\ nil), to: Redaction
  defdelegate request_approval(workroom_id, run_id, credential, attrs), to: Approvals, as: :request

  defdelegate resolve_approval(workroom_id, approval_id, credential, decision, client_command_id \\ nil),
    to: Approvals,
    as: :resolve

  defdelegate expire_stale_approvals(workroom_id), to: Approvals, as: :expire_stale_for_room
  defdelegate expire_all_stale_approvals(), to: Approvals, as: :expire_all_stale
  defdelegate join_payload(workroom_id, credential, after_seq, redaction_version), to: Query, as: :join
  defdelegate events(workroom_id, credential, opts), to: Query
  defdelegate pending_commands(workroom_id, credential), to: Commands, as: :pending
  defdelegate acknowledge_command(workroom_id, credential, attrs), to: Commands, as: :acknowledge
  defdelegate build_context(workroom, opts \\ []), to: ContextBuilder, as: :build
  defdelegate envelope(event, participants \\ %{}), to: ContextBuilder

  @spec room(String.t()) :: map() | nil
  def room(workroom_id), do: Support.get_room(workroom_id)

  @spec room_for_task(String.t()) :: map() | nil
  def room_for_task(task_id) do
    with {:ok, uuid} <- Support.cast_uuid(task_id),
         %{} = room <-
           Repo.one(
             from(w in "workrooms",
               where: w.task_id == type(^uuid, :binary_id),
               select: map(w, ^Support.room_columns())
             )
           ) do
      Support.normalize_room(room)
    else
      _other -> nil
    end
  end
end
