defmodule SymmetryControl.Archive.CollectedTurn do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "collected_turns" do
    field :session_id, :binary_id
    field :incarnation_seq, :integer, default: 1
    field :turn_seq, :integer
    field :native_entry_id, :string
    field :parent_entry_id, :string
    field :is_imported_seed, :boolean, default: false
    field :is_quarantined, :boolean, default: false
    field :payload_expired_at, :utc_datetime_usec
    field :dream_committed_at, :utc_datetime_usec
    field :role, :string
    field :model, :string
    field :tool_name, :string
    field :files_touched, {:array, :string}, default: []
    field :files_touched_text, :string, default: ""
    field :content_text, :string, default: ""
    field :content_sha256, :binary
    field :structured_payload, :map
    field :content_truncated, :boolean, default: false
    field :omitted_bytes, :integer, default: 0
    field :occurred_at, :utc_datetime_usec
    field :ingested_at, :utc_datetime_usec
  end

  def changeset(turn, attrs) do
    cast_fields = [
      :session_id,
      :incarnation_seq,
      :turn_seq,
      :native_entry_id,
      :parent_entry_id,
      :is_imported_seed,
      :is_quarantined,
      :role,
      :model,
      :tool_name,
      :files_touched,
      :files_touched_text,
      :content_text,
      :content_sha256,
      :structured_payload,
      :content_truncated,
      :omitted_bytes,
      :occurred_at
    ]

    turn
    |> Ecto.Changeset.cast(attrs, cast_fields, empty_values: [])
    |> Ecto.Changeset.validate_change(:content_text, fn :content_text, value ->
      if is_binary(value), do: [], else: [content_text: "must be a string"]
    end)
    |> Ecto.Changeset.validate_required([
      :session_id,
      :incarnation_seq,
      :turn_seq,
      :role,
      :content_sha256,
      :occurred_at
    ])
    |> Ecto.Changeset.validate_number(:incarnation_seq, greater_than: 0, less_than_or_equal_to: 2_147_483_647)
    |> Ecto.Changeset.validate_number(:turn_seq, greater_than: 0, less_than_or_equal_to: 2_147_483_647)
    |> Ecto.Changeset.validate_number(:omitted_bytes, greater_than_or_equal_to: 0, less_than_or_equal_to: 2_147_483_647)
    |> Ecto.Changeset.check_constraint(:structured_payload, name: :collected_turns_payload_check)
  end
end
