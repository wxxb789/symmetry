defmodule SymmetryControlWeb.WorkroomError do
  @moduledoc false

  import Phoenix.Controller, only: [json: 2]
  import Plug.Conn

  @not_found [
    :workroom_not_found,
    :task_not_found,
    :run_not_found,
    :event_not_found,
    :thread_not_found,
    :switch_not_found,
    :approval_not_found,
    :command_not_found,
    :worktree_not_found,
    :worktree_claim_not_found,
    :relay_not_found,
    :no_runnable_request
  ]

  @forbidden [:unauthorized, :unauthorized_credential_class, :driver_required, :worktree_claim_not_owned]

  @conflict [
    :driver_revision_mismatch,
    :mode_generation_mismatch,
    :ownership_lost,
    :idempotency_conflict,
    :worktree_claimed,
    :switch_in_progress,
    :switch_already_active,
    :switch_fence_lost,
    :stop_not_proven,
    :stop_proof_mismatch,
    :replacement_owner_present,
    :already_applied,
    :already_redacted,
    :non_monotonic_covered_seq,
    :non_contiguous_covered_seq,
    :held_steer_unknown,
    :conflicting_disposition,
    :run_not_active,
    :turn_already_active,
    :turn_already_dispatched,
    :dispatch_required,
    :turn_not_active,
    :approval_already_resolved,
    :approval_expired,
    :reply_not_stale,
    :not_steer_tracker,
    :room_sequence_conflict,
    :redaction_version_conflict,
    :covered_seq_mismatch,
    :turn_mismatch,
    :switch_identity_mismatch,
    :task_room_mismatch,
    :host_instance_mismatch,
    :run_already_active,
    :physical_attempts_exhausted,
    :relay_consent_expired,
    :relay_candidate_mismatch,
    :relay_invalid_state,
    :relay_consent_required,
    :seed_cut_mismatch,
    :invalid_seed_room_seq,
    :seed_receipt_required,
    :invalid_seed_receipt,
    :stale_redaction_version,
    :lease_expired,
    :producer_mismatch
  ]

  def respond(conn, {:ok, receipt}) do
    conn |> put_status(:ok) |> json(receipt)
  end

  def respond(conn, {:error, reason}), do: error(conn, reason)

  def error(conn, {:stale_room_seq, seq}) do
    conn
    |> put_status(:conflict)
    |> json(%{"error" => "stale_room_seq", "current_room_seq" => seq})
  end

  def error(conn, reason) when reason in @not_found do
    conn |> put_status(:not_found) |> json(%{"error" => Atom.to_string(reason)})
  end

  def error(conn, reason) when reason in @forbidden do
    conn |> put_status(:forbidden) |> json(%{"error" => Atom.to_string(reason)})
  end

  def error(conn, reason) when reason in @conflict do
    conn |> put_status(:conflict) |> json(%{"error" => Atom.to_string(reason)})
  end

  def error(conn, :unproven_stop) do
    conn |> put_status(:unprocessable_entity) |> json(%{"error" => "unproven_stop"})
  end

  def error(conn, reason) when is_atom(reason) do
    conn |> put_status(:unprocessable_entity) |> json(%{"error" => Atom.to_string(reason)})
  end

  def error(conn, _reason) do
    conn |> put_status(:unprocessable_entity) |> json(%{"error" => "rejected"})
  end
end
