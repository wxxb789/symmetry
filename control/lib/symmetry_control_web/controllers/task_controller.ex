defmodule SymmetryControlWeb.TaskController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Gdd
  alias SymmetryControl.Workrooms.Bind
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def take_driver(conn, %{"task_id" => task_id}) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        task_id
        |> Driver.take_driver(conn.assigns.credential, %{
          expected_driver_user_id: body["expected_driver_user_id"],
          expected_driver_revision: body["expected_driver_revision"],
          client_command_id: body["client_command_id"]
        })
        |> then(&WireErrors.respond(conn, &1))

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def pause_take_over(conn, %{"task_id" => task_id}) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        task_id
        |> Driver.pause_take_over(conn.assigns.credential, %{
          expected_driver_revision: body["expected_driver_revision"],
          expected_mode_generation: body["expected_mode_generation"],
          client_command_id: body["client_command_id"]
        })
        |> then(&WireErrors.respond(conn, &1))

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def gdd(conn, %{"task_id" => task_id}) do
    case Protocol.decode(conn) do
      {:ok, body} -> apply_gdd_action(conn, task_id, body)
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
    end
  end

  def switch_agent(conn, %{"task_id" => task_id}) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        case Switches.initiate(task_id, conn.assigns.credential, %{
               from_run_id: body["from_run_id"],
               to_agent_profile: body["to_agent_profile"],
               expected_driver_revision: body["expected_driver_revision"],
               source_session_id: body["source_session_id"],
               client_command_id: body["client_command_id"]
             }) do
          {:ok, receipt} -> Protocol.json(conn, :accepted, receipt)
          {:error, reason} -> WireErrors.error(conn, reason)
        end

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def bind(conn, %{"task_id" => task_id}) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        task_id
        |> Bind.bind_task(conn.assigns.credential, %{
          instance_id: body["instance_id"],
          local_worktree_id: body["local_worktree_id"],
          expected_driver_revision: body["expected_driver_revision"],
          client_command_id: body["client_command_id"]
        })
        |> then(&WireErrors.respond(conn, &1))

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  defp apply_gdd_action(conn, task_id, %{"action" => "pause_take_over"} = body) do
    task_id
    |> Driver.pause_take_over(conn.assigns.credential, %{
      expected_driver_revision: body["expected_driver_revision"],
      expected_mode_generation: body["expected_mode_generation"],
      client_command_id: body["client_command_id"]
    })
    |> then(&WireErrors.respond(conn, &1))
  end

  defp apply_gdd_action(conn, task_id, %{"action" => "resume_gdd"} = body) do
    attrs =
      %{
        expected_driver_revision: body["expected_driver_revision"],
        expected_mode_generation: body["expected_mode_generation"],
        client_command_id: body["client_command_id"]
      }
      |> maybe_put(:base_branch, body)
      |> maybe_put(:consented_paths, body)

    task_id
    |> Gdd.resume_gdd(conn.assigns.credential, attrs)
    |> then(&WireErrors.respond(conn, &1))
  end

  defp apply_gdd_action(conn, _task_id, _body), do: WireErrors.error(conn, :invalid_action)

  defp maybe_put(attrs, key, body) do
    if Map.has_key?(body, to_string(key)), do: Map.put(attrs, key, body[to_string(key)]), else: attrs
  end
end
