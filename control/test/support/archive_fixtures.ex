defmodule SymmetryControl.Fixtures.Archive do
  @moduledoc """
  Archive ingest requests. `instance` is a `Fixtures.enroll/2` result and
  `repository` the `full_name` of a `Fixtures.repository/2` row.

      body = Archive.body(instance, "acme/widgets", [%{"turns" => [Archive.turn(1, "hi")]}])
      response = Archive.ingest!(instance, body)
  """

  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.Fixtures

  def body(instance, repository, sessions) do
    %{
      "schema_version" => "symmetry.v2.archive_ingest_request",
      "batch_id" => Ecto.UUID.generate(),
      "instance_id" => instance.id,
      "sessions" => Enum.map(sessions, &session(repository, &1))
    }
  end

  def session(repository, attrs \\ %{}) do
    Map.merge(
      %{
        "native_session_id" => Fixtures.unique("native"),
        "harness_kind" => "claude_code",
        "origin" => "local_adhoc",
        "repository_slug" => repository,
        "started_at" => "2026-12-01T10:00:00Z",
        "last_activity_at" => "2026-12-01T10:05:00Z",
        "turns" => [turn(1, "content")]
      },
      attrs
    )
  end

  def turn(turn_seq, content, attrs \\ %{}) do
    Map.merge(
      %{
        "incarnation_seq" => 1,
        "turn_seq" => turn_seq,
        "role" => "assistant",
        "content_text" => content,
        "content_sha256" => Fixtures.sha256(content),
        "occurred_at" => "2026-12-01T10:00:01Z"
      },
      attrs
    )
  end

  def gzip(body), do: body |> Jason.encode!() |> :zlib.gzip()

  def ingest(instance, body), do: Ingest.ingest(instance.credential, body)

  def ingest!(instance, body) do
    {:ok, response} = ingest(instance, body)
    response
  end
end
