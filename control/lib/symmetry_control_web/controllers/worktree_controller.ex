defmodule SymmetryControlWeb.WorktreeController do
  @moduledoc """
  Instance-token endpoints for physical worktree registration, heartbeat, and
  the single-writer claim. Every response is a bounded v2 envelope.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Worktrees
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def register(conn, %{"instance_id" => instance_id, "local_worktree_id" => local_worktree_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      if attrs["instance_id"] == instance_id and attrs["worktree_id"] == local_worktree_id do
        case Worktrees.register(attrs, conn.assigns.credential) do
          {:ok, {outcome, ack}} ->
            conn
            |> put_status(if(outcome == :created, do: :created, else: :ok))
            |> json(ack)

          {:error, reason} ->
            WireErrors.error(conn, reason)
        end
      else
        WireErrors.error(conn, :worktree_payload_path_mismatch)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> malformed(conn, code, message)
    end
  end

  def heartbeat(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      if attrs["instance_id"] == instance_id do
        case Worktrees.heartbeat(attrs, conn.assigns.credential) do
          {:ok, ack} ->
            json(conn, Map.merge(%{"schema_version" => "symmetry.v2.worktree_heartbeat_ack"}, ack))

          {:error, reason} ->
            WireErrors.error(conn, reason)
        end
      else
        WireErrors.error(conn, :instance_mismatch)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> malformed(conn, code, message)
    end
  end

  def claim(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      case Worktrees.claim(attrs, conn.assigns.credential) do
        {:ok, ack} -> json(conn, ack)
        {:error, reason} -> WireErrors.error(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> malformed(conn, code, message)
    end
  end

  def release(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      case Worktrees.release(attrs, conn.assigns.credential) do
        {:ok, ack} -> json(conn, ack)
        {:error, reason} -> WireErrors.error(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> malformed(conn, code, message)
    end
  end

  defp malformed(conn, code, message) do
    WireErrors.error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: to_string(code)},
      detail: message
    )
  end
end
