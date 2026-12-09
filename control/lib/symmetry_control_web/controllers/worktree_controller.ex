defmodule SymmetryControlWeb.WorktreeController do
  @moduledoc """
  Instance-token endpoints for physical worktree registration, heartbeat, and
  the single-writer claim. Every response is a bounded v2 envelope.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Worktrees
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.WireErrors

  @ack_schema "symmetry.v2.worktree_ack"

  def register(conn, %{"instance_id" => instance_id, "local_worktree_id" => local_worktree_id}) do
    with :ok <- authorize_instance(conn, instance_id),
         {:ok, attrs} <- ContractRequest.decode(conn, :worktree_registration) do
      if attrs["instance_id"] == instance_id and attrs["worktree_id"] == local_worktree_id do
        case Worktrees.register(attrs, conn.assigns.credential) do
          {:ok, {outcome, ack}} ->
            conn
            |> put_status(if(outcome == :created, do: :created, else: :ok))
            |> json(ack)

          {:error, reason} ->
            WireErrors.respond(conn, reason)
        end
      else
        conn |> put_status(:conflict) |> json(%{"error" => "worktree_payload_path_mismatch"})
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def heartbeat(conn, %{"instance_id" => instance_id}) do
    with :ok <- authorize_instance(conn, instance_id),
         {:ok, attrs} <- ContractRequest.decode(conn, :worktree_heartbeat) do
      if attrs["instance_id"] == instance_id do
        case Worktrees.heartbeat(attrs, conn.assigns.credential) do
          {:ok, ack} ->
            json(conn, Map.merge(%{"schema_version" => "symmetry.v2.worktree_heartbeat_ack"}, ack))

          {:error, reason} ->
            WireErrors.respond(conn, reason)
        end
      else
        WireErrors.respond(conn, :instance_mismatch)
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def claim(conn, %{"instance_id" => instance_id}) do
    with :ok <- authorize_instance(conn, instance_id),
         {:ok, attrs} <- ContractRequest.decode(conn, :worktree_claim) do
      case Worktrees.claim(attrs, conn.assigns.credential) do
        {:ok, ack} -> json(conn, Map.put(ack, :schema_version, @ack_schema))
        {:error, reason} -> WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def release(conn, %{"instance_id" => instance_id}) do
    with :ok <- authorize_instance(conn, instance_id),
         {:ok, attrs} <- ContractRequest.decode(conn, :worktree_release) do
      case Worktrees.release(attrs, conn.assigns.credential) do
        {:ok, ack} -> json(conn, Map.put(ack, :schema_version, @ack_schema))
        {:error, reason} -> WireErrors.respond(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.respond(conn, reason)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  defp authorize_instance(%{assigns: %{credential: %Credential{kind: :instance_token, instance_id: bound}}}, instance_id) do
    if bound == instance_id, do: :ok, else: {:error, :instance_mismatch}
  end

  defp authorize_instance(_conn, _instance_id), do: {:error, :unauthorized}
end
