defmodule SymmetryControl.Execution.Fence.Caller do
  @moduledoc """
  Caller revocation and run ownership checks of the Run Fence.

  Precedence is fixed for every entry point: caller revocation -> ownership -> run
  instance revocation. Checking the owned run's revocation first would leak its status
  to an unrevoked unrelated caller.

  Each revocation check takes `FOR SHARE` on the `instances` row, so it must run inside
  the caller's transaction, at the position `SymmetryControl.Execution.Fence` gives it
  in the lock order.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @doc "Checks that `credential` is unrevoked and owns `run`."
  @spec authorize(map(), Credential.t()) :: :ok | {:error, :credential_revoked | :unauthorized}
  def authorize(run, credential) do
    check(run, instance_id(credential), token_sha256(credential), fn -> owns?(run, credential) end)
  end

  @doc """
  Checks that `instance_id` is unrevoked and owns `run`. An instance-token `credential`
  additionally binds the check to the caller's current token.
  """
  @spec authorize_instance(map(), String.t(), Credential.t() | nil) ::
          :ok | {:error, :credential_revoked | :unauthorized}
  def authorize_instance(run, instance_id, credential) do
    check(run, instance_id, token_sha256(credential), fn -> run.instance_id == UUID.cast!(instance_id) end)
  end

  @doc "See `SymmetryControl.Execution.Fence.verify_instance_active!/1`."
  @spec verify_active!(Credential.t()) :: :ok
  def verify_active!(%Credential{instance_id: instance_id} = credential) when is_binary(instance_id) do
    case check_active(instance_id, token_sha256(credential)) do
      :ok -> :ok
      {:error, reason} -> Repo.rollback(reason)
    end
  end

  def verify_active!(_credential), do: :ok

  defp check(run, caller_instance_id, expected_token_sha256, owns?) do
    with :ok <- check_active(caller_instance_id, expected_token_sha256),
         :ok <- if(owns?.(), do: :ok, else: {:error, :unauthorized}) do
      if not is_nil(caller_instance_id) and UUID.string(caller_instance_id) == UUID.string(run.instance_id),
        do: :ok,
        else: check_active(run.instance_id, nil)
    end
  end

  defp owns?(run, %Credential{kind: :instance_token, instance_id: instance_id}), do: run.instance_id == instance_id
  defp owns?(run, %Credential{kind: :run_token, id: run_id}), do: run.id == run_id
  defp owns?(_run, _credential), do: false

  defp instance_id(%Credential{instance_id: instance_id}), do: instance_id
  defp instance_id(_credential), do: nil

  defp token_sha256(%Credential{kind: :instance_token, raw_token: raw_token})
       when is_binary(raw_token) and raw_token != "", do: Token.hash(raw_token)

  defp token_sha256(%Credential{kind: :instance_token, record: %{token_sha256: token_sha256}})
       when is_binary(token_sha256) and token_sha256 != "", do: token_sha256

  defp token_sha256(_credential), do: nil

  defp check_active(nil, _expected_token_sha256), do: :ok

  defp check_active(instance_id, expected_token_sha256) do
    case lock_auth_state(instance_id) do
      %{revoked?: false, token_sha256: current_sha256} ->
        if is_nil(expected_token_sha256) or
             (is_binary(current_sha256) and byte_size(current_sha256) == byte_size(expected_token_sha256) and
                Token.secure_compare(current_sha256, expected_token_sha256)) do
          :ok
        else
          {:error, :credential_revoked}
        end

      _revoked_or_missing ->
        {:error, :credential_revoked}
    end
  end

  defp lock_auth_state(instance_id) do
    case UUID.cast(instance_id) do
      {:ok, uuid} ->
        # Accounts.revoke_instance and re-enrollment token rotation update non-key columns
        # (FOR NO KEY UPDATE / FOR UPDATE), which strictly conflicts with FOR SHARE and
        # serializes revocation and rotation against fenced mutations.
        Repo.one(
          from(i in "instances",
            where: i.id == type(^uuid, :binary_id),
            select: %{revoked?: not is_nil(i.revoked_at), token_sha256: i.token_sha256},
            lock: "FOR SHARE"
          )
        )

      :error ->
        nil
    end
  end
end
