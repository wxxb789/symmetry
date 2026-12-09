defmodule SymmetryControl.Archive.RunSessionSegment do
  @moduledoc false
  use Ecto.Schema

  @primary_key false
  schema "run_session_segments" do
    field :run_id, :binary_id, primary_key: true
    field :session_id, :binary_id, primary_key: true
    field :incarnation_seq, :integer, primary_key: true
    field :from_turn_seq, :integer
    field :to_turn_seq, :integer
  end
end
