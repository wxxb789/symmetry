defmodule SymmetryControl.Runs do
  @moduledoc """
  Fenced run progress and bounded late-terminal settlement.

  Live mutations require an unexpired lease. A new terminal transition is
  accepted within `lease_expires_at + 8 minutes`; an exact stored
  `(run_id, transition_id)` plus canonical body replay stays idempotent forever,
  including after a daemon restart that presents only its durable
  `instance_token`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo

  @terminal_grace_seconds 480

  @type settlement_error ::
          :run_not_found
          | :unauthorized
          | :ownership_lost
          | :idempotency_conflict
          | :terminal_already_settled
          | :terminal_grace_expired
          | :lease_expired

  @spec settle_terminal(String.t(), String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, settlement_error()}
  def settle_terminal(run_id, transition_id, body, credential) do
    digest = CanonicalJson.sha256(body)

    Repo.transaction(fn ->
      run = Accounts.run_row(run_id) || Repo.rollback(:run_not_found)
      authorize_run!(run, credential)

      cond do
        run.terminal_transition_id == transition_id ->
          replay(run, digest)

        not is_nil(run.terminal_transition_id) ->
          Repo.rollback(:terminal_already_settled)

        true ->
          authorize_fence!(run, body)
          settle(run, transition_id, body, digest)
      end
    end)
  end

  defp replay(run, digest) do
    stored = run.terminal_body_sha256 || <<>>

    if byte_size(stored) == byte_size(digest) and Token.secure_compare(stored, digest) do
      {:replayed, receipt(run, true)}
    else
      Repo.rollback(:idempotency_conflict)
    end
  end

  defp settle(run, transition_id, body, digest) do
    case lease_deadline(run.id) do
      nil ->
        Repo.rollback(:terminal_grace_expired)

      expires_at ->
        if DateTime.after?(now(), DateTime.shift(expires_at, second: @terminal_grace_seconds)) do
          Repo.rollback(:terminal_grace_expired)
        else
          {1, _rows} =
            Repo.update_all(
              from(r in "runs", where: r.id == type(^run.id, :binary_id) and is_nil(r.terminal_transition_id)),
              set: [
                state: body["state"],
                terminal_transition_id: transition_id,
                terminal_body_sha256: digest,
                terminal_body: body,
                terminal_accepted_at: now(),
                updated_at: now()
              ]
            )

          accepted = %{run | terminal_transition_id: transition_id, state: body["state"], terminal_body_sha256: digest}
          {:accepted, receipt(accepted, false)}
        end
    end
  end

  defp receipt(run, replayed) do
    %{
      "run_id" => run.id,
      "transition_id" => run.terminal_transition_id,
      "state" => run.state,
      "replayed" => replayed
    }
  end

  defp lease_deadline(run_id) do
    Repo.one(from(l in "leases", where: l.run_id == type(^run_id, :binary_id), select: l.expires_at))
  end

  defp authorize_run!(run, %Credential{kind: :run_token, id: run_id}) do
    if run.id == run_id, do: :ok, else: Repo.rollback(:unauthorized)
  end

  defp authorize_run!(run, %Credential{kind: :instance_token, instance_id: instance_id}) do
    if run.instance_id == instance_id, do: :ok, else: Repo.rollback(:unauthorized)
  end

  defp authorize_run!(_run, _credential), do: Repo.rollback(:unauthorized)

  defp authorize_fence!(run, body) do
    if run.claim_id == body["claim_id"] and run.generation == body["generation"] do
      :ok
    else
      Repo.rollback(:ownership_lost)
    end
  end

  @spec record_progress(String.t(), map(), Credential.t()) :: :ok | {:error, settlement_error()}
  def record_progress(run_id, attrs, %Credential{kind: :run_token, record: %{run: run, lease: lease}}) do
    cond do
      run.id != run_id -> {:error, :unauthorized}
      lease.claim_id != run.claim_id -> {:error, :ownership_lost}
      DateTime.after?(now(), lease.expires_at) -> {:error, :lease_expired}
      true -> apply_progress(run_id, attrs)
    end
  end

  def record_progress(_run_id, _attrs, _credential), do: {:error, :unauthorized}

  defp apply_progress(run_id, attrs) do
    {1, _rows} =
      Repo.update_all(
        from(r in "runs", where: r.id == type(^run_id, :binary_id)),
        set: [observed_room_seq: attrs.observed_room_seq, updated_at: now()]
      )

    :ok
  end

  defp now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)
end
