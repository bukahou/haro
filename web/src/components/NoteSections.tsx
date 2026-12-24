// 服务端写好的几段（标题 + 几条）：导出里面有什么、注销会怎样。照给的顺序，一字不改。
import type { NoteSection } from "@/api/generated/model";

export function NoteSections({ sections }: { sections: NoteSection[] }) {
  return sections.map((section) => (
    <section key={section.title}>
      <h3 className="b mb-1.5">{section.title}</h3>
      <ul className="notes">
        {section.items.map((item, index) => (
          <li key={index}>{item}</li>
        ))}
      </ul>
    </section>
  ));
}
