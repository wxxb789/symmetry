defmodule SymmetryControl.Archive.MemoryCitation do
  @moduledoc false
  use Ecto.Schema

  @primary_key false
  schema "memory_citations" do
    field :revision_id, :binary_id, primary_key: true
    field :turn_id, :binary_id, primary_key: true
    field :session_id, :binary_id
    field :incarnation_seq, :integer
    field :turn_seq, :integer
    field :is_quarantined, :boolean, default: false
    field :excerpt, :string
  end
end
