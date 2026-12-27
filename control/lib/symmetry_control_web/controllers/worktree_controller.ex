defmodule SymmetryControlWeb.WorktreeController do
  @moduledoc """
  Instance-token endpoints for physical worktree registration, heartbeat and
  same-Run stop acknowledgement. Every response is a bounded v2 envelope.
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
            Protocol.json(conn, if(outcome == :created, do: :created, else: :ok), ack)

          {:error, reason} ->
            WireErrors.error(conn, reason)
        end
      else
        WireErrors.error(conn, :worktree_payload_path_mismatch)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
    end
  end

  def heartbeat(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      if attrs["instance_id"] == instance_id do
        case Worktrees.heartbeat(attrs, conn.assigns.credential) do
          {:ok, ack} ->
            Protocol.json(conn, :ok, Map.merge(%{"schema_version" => "symmetry.v2.worktree_heartbeat_ack"}, ack))

          {:error, reason} ->
            WireErrors.error(conn, reason)
        end
      else
        WireErrors.error(conn, :instance_mismatch)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
    end
  end

  def release(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      case Worktrees.release(attrs, conn.assigns.credential) do
        {:ok, ack} -> Protocol.json(conn, :ok, ack)
        {:error, reason} -> WireErrors.error(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
    end
  end

  def no_launch_stop(conn, %{"instance_id" => instance_id}) do
    with :ok <- WireErrors.authorize_instance(conn, instance_id),
         {:ok, attrs} <- Protocol.decode(conn) do
      case Worktrees.no_launch_stop(attrs, conn.assigns.credential) do
        {:ok, ack} -> Protocol.json(conn, :ok, ack)
        {:error, reason} -> WireErrors.error(conn, reason)
      end
    else
      {:error, reason} -> WireErrors.error(conn, reason)
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
    end
  end
end
