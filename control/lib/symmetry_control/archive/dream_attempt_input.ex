defmodule SymmetryControl.Archive.DreamAttemptInput do
  @moduledoc false
  use Ecto.Schema

  @primary_key false
  schema "dream_attempt_inputs" do
    field :claim_attempt_id, :binary_id, primary_key: true
    field :turn_id, :binary_id, primary_key: true
    field :session_id, :binary_id
    field :input_kind, :string
  end
end
