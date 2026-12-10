defmodule SymmetryControl.Archive.MemoryRevision do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "memory_revisions" do
    field :note_id, :binary_id
    field :project_id, :binary_id
    field :revision, :integer
    field :title, :string
    field :summary_line, :string
    field :body_markdown, :string
    field :authored_by_kind, :string
    field :authored_by_user_id, :binary_id
    field :human_verified, :boolean, default: false
    field :is_quarantined, :boolean, default: false
    field :disposition, :string, default: "proposed"
    field :dream_batch_id, :binary_id
    field :claim_attempt_id, :binary_id
    field :inserted_at, :utc_datetime_usec
  end
end
