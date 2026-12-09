defmodule SymmetryControlWeb.TaskController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Workrooms
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.WorkroomError

  def take_driver(conn, %{"task_id" => task_id}) do
    with_body(conn, fn body ->
      task_id
      |> Workrooms.take_driver(conn.assigns.credential, %{
        expected_driver_user_id: body["expected_driver_user_id"],
        expected_driver_revision: body["expected_driver_revision"],
        client_command_id: body["client_command_id"]
      })
      |> then(&WorkroomError.respond(conn, &1))
    end)
  end

  def pause_take_over(conn, %{"task_id" => task_id}) do
    with_body(conn, fn body ->
      task_id
      |> Workrooms.pause_take_over(conn.assigns.credential, %{
        expected_driver_revision: body["expected_driver_revision"],
        expected_mode_generation: body["expected_mode_generation"],
        client_command_id: body["client_command_id"]
      })
      |> then(&WorkroomError.respond(conn, &1))
    end)
  end

  def switch_agent(conn, %{"task_id" => task_id}) do
    with_body(conn, fn body ->
      case Workrooms.initiate_switch(task_id, conn.assigns.credential, %{
             from_run_id: body["from_run_id"],
             to_agent_profile: body["to_agent_profile"],
             expected_driver_revision: body["expected_driver_revision"],
             source_session_id: body["source_session_id"],
             source_end_offset: body["source_end_offset"],
             client_command_id: body["client_command_id"]
           }) do
        {:ok, receipt} -> conn |> put_status(:accepted) |> json(receipt)
        {:error, reason} -> WorkroomError.error(conn, reason)
      end
    end)
  end

  defp with_body(conn, fun) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} -> fun.(body)
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end
end
