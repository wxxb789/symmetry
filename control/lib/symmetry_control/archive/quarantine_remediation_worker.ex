defmodule SymmetryControl.Archive.QuarantineRemediationWorker do
  @moduledoc """
  Durable Oban recovery worker for `quarantine_remediations`.

  Every Quarantine redaction transaction persists a durable
  `quarantine_remediations` row AND enqueues this worker inside the same
  PostgreSQL transaction. The caller also runs `Quarantine.apply_remediation/1`
  immediately post-commit; both paths are idempotent and lock-ordered so a
  crash between core redaction and credential remediation never leaves a
  matched credential unrotated or its active leases live.
  """

  use Oban.Worker, queue: :archive, max_attempts: 10

  alias SymmetryControl.Archive.Quarantine

  @impl Oban.Worker
  def perform(%Oban.Job{args: %{"remediation_id" => remediation_id}}) when is_binary(remediation_id) do
    case Quarantine.apply_remediation(remediation_id) do
      {:ok, _result} -> :ok
      {:error, :not_found} -> :ok
      {:error, reason} -> {:error, reason}
    end
  end
end
