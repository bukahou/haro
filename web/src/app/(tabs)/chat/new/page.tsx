"use client";

import { Suspense } from "react";

import { NewConversation } from "@/components/chat/NewConversation";

export default function NewConversationPage() {
  return (
    <Suspense>
      <NewConversation />
    </Suspense>
  );
}
