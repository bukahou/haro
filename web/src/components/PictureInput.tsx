"use client";

// 选图、选文件的按钮：一次能选几份。shoot = 直接开相机拍一张（只在用手指点的设备上显示：有的手机的选图界面里没有拍照）。
import clsx from "clsx";
import { useRef } from "react";

export const imageTypes = "image/jpeg,image/png,image/webp";
// 选文件时先列出来的几种（只是方便挑：收不收由服务端看内容说）。写扩展名：各系统给 md、csv 写的类型不一样
const documentTypes = ".pdf,.txt,.md,.markdown,.csv,application/pdf,text/plain,text/markdown,text/csv";

interface PickerProps {
  onPick: (files: File[]) => void;
  label: string;
  className: string;
  disabled?: boolean;
  children: React.ReactNode;
}

function Picker({ onPick, label, className, disabled, children, ...input }: PickerProps & { accept: string; multiple?: boolean; capture?: "environment" }) {
  const box = useRef<HTMLInputElement>(null);
  return (
    <>
      <button type="button" className={className} disabled={disabled} onClick={() => box.current?.click()} aria-label={label} title={label}>
        {children}
      </button>
      <input
        ref={box}
        type="file"
        {...input}
        hidden
        disabled={disabled}
        onChange={(event) => {
          const files = [...(event.target.files ?? [])];
          event.target.value = ""; // 同一份再选一次也算
          if (files.length) onPick(files);
        }}
      />
    </>
  );
}

export function PictureInput({ shoot, single, className, ...picker }: PickerProps & { shoot?: boolean; single?: boolean }) {
  return <Picker {...picker} className={clsx(className, shoot && "touch-only")} accept={imageTypes} multiple={!shoot && !single} capture={shoot ? "environment" : undefined} />;
}

export const DocumentInput = (picker: PickerProps) => <Picker {...picker} accept={documentTypes} multiple />;

// 拖进来、贴进来的里面，哪几个是图片（是哪种图、要不要由服务端说）
export const isImage = (file: File) => file.type.startsWith("image/");
