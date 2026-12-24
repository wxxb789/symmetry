import type { Meta, StoryObj } from "storybook-solidjs-vite";

function NamelessButton() {
  return <button type="button" class="h-8 w-20" />;
}

const meta = {
  title: "Verification/Accessibility negative control",
  component: NamelessButton,
} satisfies Meta<typeof NamelessButton>;

export default meta;
export const MissingAccessibleName: StoryObj<typeof meta> = {};
