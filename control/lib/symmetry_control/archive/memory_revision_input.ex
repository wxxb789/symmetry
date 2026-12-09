defmodule SymmetryControl.Archive.MemoryRevisionInput do
  @moduledoc false
  use Ecto.Schema

  @primary_key false
  schema "memory_revision_inputs" do
    field :revision_id, :binary_id, primary_key: true
    field :turn_id, :binary_id, primary_key: true
  end
end
