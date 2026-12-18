// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import android.net.LocalSocket;
import android.os.ParcelFileDescriptor;
import android.system.ErrnoException;
import android.system.Os;
import android.system.OsConstants;
import android.system.StructStat;

import java.io.Closeable;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.FileDescriptor;
import java.io.IOException;
import java.nio.ByteBuffer;

/** Transport for one session's decoded NV12 or P010 images. */
final class VideoFrames implements Closeable {
    final int width, height;
    private final LocalSocket peer;
    private final DataInputStream input;
    private final AvcProtocol stream;
    private final int luma;
    private final byte[] claim = new byte[1];
    private ByteBuffer mapped;
    private long device, inode;
    long direct;

    VideoFrames(LocalSocket peer, DataInputStream input, AvcProtocol stream) {
        this.peer = peer;
        this.input = input;
        this.stream = stream;
        width = stream.width;
        height = stream.height;
        luma = width * height * (stream.tenBit ? 2 : 1);
    }

    private static native ByteBuffer map(int fd, int length);
    private static native void unmap(ByteBuffer data);

    @Override public void close() {
        if (mapped != null) {
            unmap(mapped);
            mapped = null;
        }
    }

    // Received descriptors are not trusted. Verify the underlying object and
    // range on every frame. A mapping is kept alive only for this stream.
    private void check(FileDescriptor fd, long start, int offset) throws IOException, ErrnoException {
        StructStat st = Os.fstat(fd);
        if (!OsConstants.S_ISREG(st.st_mode) || st.st_uid != android.os.Process.myUid() || start < 0
                || offset < luma || offset > luma + 65536 || start + offset + luma / 2 > st.st_size)
            throw new IOException("Invalid video surface");
        if (mapped != null) {
            if (device != st.st_dev || inode != st.st_ino || mapped.capacity() != st.st_size)
                throw new IOException("Surface memory changed during playback");
            return;
        }
        try (ParcelFileDescriptor copy = ParcelFileDescriptor.dup(fd)) {
            String name = Os.readlink("/proc/self/fd/" + copy.getFd());
            if (!"/memfd:idroid-surfaces (deleted)".equals(name))
                throw new IOException("Invalid video surface storage");
            if (st.st_size <= Integer.MAX_VALUE && DisplayLink.LOADED) {
                mapped = map(copy.getFd(), (int) st.st_size);
                device = st.st_dev;
                inode = st.st_ino;
            }
        }
    }

    private void plane(FileDescriptor memory, ByteBuffer data, long offset) throws IOException, ErrnoException {
        if (memory != null && mapped != null) {
            mapped.position((int) offset);
            mapped.put(data);
            return;
        }
        while (data.hasRemaining()) {
            int n = memory == null ? Os.write(peer.getFileDescriptor(), data) : Os.pwrite(memory, data, offset);
            if (n <= 0) throw new IOException("Short video write");
            offset += n;
        }
    }

    // The guest locks the pool buffer after receiving the tag. Send the
    // acknowledgement only after both planes have been written.
    void write(DataOutputStream out, int tag, ByteBuffer y, ByteBuffer uv, ByteBuffer cr)
            throws IOException, ErrnoException {
        out.writeInt(tag);
        int mode = stream.surfaces ? input.readUnsignedByte() : 0;
        FileDescriptor[] fds = stream.surfaces ? peer.getAncillaryFileDescriptors() : null;
        try {
            if (mode == 2) return; // replayed reference or do-not-output picture
            FileDescriptor memory = null;
            long start = 0;
            int offset = luma;
            if (mode != 0) {
                if (mode != 1 || fds == null || fds.length != 2 || !OsConstants.S_ISFIFO(Os.fstat(fds[0]).st_mode))
                    throw new IOException("Missing surface fence or memory");
                memory = fds[1];
                start = input.readInt();
                offset = input.readInt();
                check(memory, start, offset);
                // The kernel can reclaim the token before the first write.
                // Once claimed, hold the read end until all writes stop.
                if (Os.read(fds[0], claim, 0, 1) != 1 || claim[0] != 1)
                    throw new IOException("Cancelled surface write");
            }
            int length = uv.remaining();
            plane(memory, y, start);
            plane(memory, uv, start + offset);
            if (cr != null) {
                // The interleaved Cb view may be missing its last Cr byte.
                cr.position(cr.limit() - (luma / 2 - length));
                plane(memory, cr, start + offset + length);
            }
        } finally {
            if (fds != null) for (FileDescriptor fd : fds) Os.close(fd);
        }
        if (mode == 1) {
            out.writeInt(1);
            direct++;
        }
    }
}
