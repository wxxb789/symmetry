defmodule SymmetryControl.ArchiveFixtures do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Accounts
  alias SymmetryControl.Repo

  def project(team \\ Accounts.ensure_team!(), attrs \\ %{}) do
    unique = Ecto.UUID.generate()

    defaults = %{
      team_id: Ecto.UUID.dump!(team.id),
      name: attrs[:name] || "Project #{unique}",
      slug: attrs[:slug] || "project-#{unique}"
    }

    %{id: id} =
      "projects"
      |> Repo.insert_all([defaults], returning: [:id])
      |> elem(1)
      |> hd()

    %{id: Ecto.UUID.load!(id), team_id: team.id}
  end

  def repository(project, full_name \\ nil) do
    full_name = full_name || "org/repo-#{System.unique_integer([:positive])}"

    %{id: id} =
      "repositories"
      |> Repo.insert_all(
        [%{project_id: Ecto.UUID.dump!(project.id), provider: "github", full_name: full_name}],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    %{id: Ecto.UUID.load!(id), project_id: project.id, full_name: full_name}
  end

  def instance_credential(token) do
    {:ok, credential} = Accounts.authenticate_instance(token)
    credential
  end

  def body(instance, repository, sessions) do
    %{
      "schema_version" => "symmetry.v2.archive_ingest_request",
      "batch_id" => Ecto.UUID.generate(),
      "instance_id" => instance.id,
      "sessions" =>
        Enum.map(sessions, fn session ->
          Map.merge(
            %{
              "native_session_id" => "native-#{System.unique_integer([:positive])}",
              "harness_kind" => "claude_code",
              "origin" => "local_adhoc",
              "repository_slug" => repository.full_name,
              "started_at" => "2026-12-01T10:00:00Z",
              "last_activity_at" => "2026-12-01T10:05:00Z"
            },
            session
          )
        end)
    }
  end

  def turn(turn_seq, content, attrs \\ %{}) do
    Map.merge(
      %{
        "incarnation_seq" => 1,
        "turn_seq" => turn_seq,
        "role" => "assistant",
        "content_text" => content,
        "content_sha256" => :sha256 |> :crypto.hash(content) |> Base.encode16(case: :lower),
        "occurred_at" => "2026-12-01T10:00:01Z"
      },
      attrs
    )
  end

  def gzip(payload) do
    payload
    |> Jason.encode!()
    |> :zlib.gzip()
  end

  def ingest_body(token, body) do
    credential = instance_credential(token)
    SymmetryControl.Archive.Ingest.ingest(credential, body)
  end

  def ingest!(token, body) do
    {:ok, response} = ingest_body(token, body)
    response
  end

  def mark_terminal!(session_id) do
    Repo.update_all(
      from(s in SymmetryControl.Archive.CollectedSession, where: s.id == ^session_id),
      set: [outcome: "succeeded"]
    )
  end
end
