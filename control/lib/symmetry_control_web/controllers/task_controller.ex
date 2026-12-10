defmodule SymmetryControlWeb.TaskController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Gdd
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

  def gdd(conn, %{"task_id" => task_id}) do
    case ContractRequest.decode(conn, :gdd_control_action) do
      {:ok, %{"action" => "pause_take_over"} = body} ->
        task_id
        |> Workrooms.pause_take_over(conn.assigns.credential, %{
          expected_driver_revision: body["expected_driver_revision"],
          expected_mode_generation: body["expected_mode_generation"],
          client_command_id: body["client_command_id"]
        })
        |> then(&WorkroomError.respond(conn, &1))

      {:ok, %{"action" => "resume_gdd"} = body} ->
        attrs =
          %{
            expected_driver_revision: body["expected_driver_revision"],
            expected_mode_generation: body["expected_mode_generation"],
            client_command_id: body["client_command_id"]
          }
          |> then(&if(Map.has_key?(body, "base_branch"), do: Map.put(&1, :base_branch, body["base_branch"]), else: &1))
          |> then(
            &if(Map.has_key?(body, "consented_paths"),
              do: Map.put(&1, :consented_paths, body["consented_paths"]),
              else: &1
            )
          )

        task_id
        |> Gdd.resume_gdd(conn.assigns.credential, attrs)
        |> then(&WorkroomError.respond(conn, &1))

      {:ok, _other} ->
        conn |> put_status(:unprocessable_entity) |> json(%{"error" => "invalid_action"})

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def switch_agent(conn, %{"task_id" => task_id}) do
    with_body(conn, fn body ->
      case Workrooms.initiate_switch(task_id, conn.assigns.credential, %{
             from_run_id: body["from_run_id"],
             to_agent_profile: body["to_agent_profile"],
             expected_driver_revision: body["expected_driver_revision"],
             source_session_id: body["source_session_id"],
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
